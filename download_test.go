package bdds

import (
	"bytes"
	"context"
	"crypto/sha1" // BDDS publishes SHA-1 file checksums
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The download tests replay the file download endpoint as the live BDDS server
// answered on 2026-12-26 for product 20, delivery 470, file 7850
// (Full_Text_ES_frontfile.zip, 406624 bytes, the file recorded under
// testdata/download). These exchanges were captured over HTTP/2:
//
//	no Range                                  -> 200, Content-Length: 406624,
//	                                             Accept-Ranges: bytes, ETag
//	Range: bytes=100-299                      -> 206, Content-Length: 200, ETag,
//	                                             Content-Range: bytes 100-299/406624
//	Range: bytes=406000- + If-Range: <ETag>   -> 206, Content-Length: 624, ETag,
//	                                             Content-Range: bytes 406000-406623/406624
//	Range: bytes=406000- + If-Range: <stale>  -> 200, the whole file, current ETag
//	Range: bytes=406624-                      -> 416, Content-Length: 0,
//	                                             Accept-Ranges: bytes, no ETag,
//	                                             Content-Range: bytes */406624
//	Range: bytes=406623- + If-Range: <ETag>   -> 206, Content-Length: 1, ETag,
//	  + Accept-Encoding: identity                Content-Range: bytes 406623-406623/406624
//
// The server sent no Last-Modified and no Content-Encoding header in any of
// them. The returned bytes were compared with the recorded file and matched.
//
// replayServer reproduces exactly these answers. What the live server was
// never seen to do - break a stream, stall, or answer with a malformed or
// mismatching range - cannot be captured: tests for those cases say so and
// alter one replayed answer by hand, always with the recorded file as body.
const (
	// capturedETag is the ETag of the recorded file: storage path plus
	// generation number.
	capturedETag = `"p-epo-bdds-euwe3-gcs-bddspubprod/94/2025/09/Full_Text_ES_frontfile.zip/1756994543836756"`
	// capturedStaleETag is the non-matching If-Range value sent in the
	// capture; the server answered it with 200 and the whole file.
	capturedStaleETag = `"p-epo-bdds-euwe3-gcs-bddspubprod/94/2025/09/Full_Text_ES_frontfile.zip/1111111111111111"`
	// capturedChecksum is the SHA-1 BDDS lists for the recorded file
	// (testdata/examples/04-DownloadFile.json).
	capturedChecksum = "D544837FCCCB6C9FBF6B19D73461961345BA7803"
	// capturedSize is the size of the recorded file.
	capturedSize = 406624
)

func recordedDownload(t *testing.T) []byte {
	t.Helper()
	content, err := os.ReadFile("testdata/download/Full_Text_ES_frontfile.zip")
	if err != nil {
		t.Fatalf("read recorded download: %v", err)
	}
	if len(content) != capturedSize {
		t.Fatalf("recorded download has %d bytes, the capture was taken for %d", len(content), capturedSize)
	}
	return content
}

// replayServer answers download requests like the captured exchanges above.
type replayServer struct {
	// cuts[i] makes the i-th request (0-based) announce its full body but
	// break the stream after that many body bytes: a closed connection on
	// HTTP/1.1, a stream reset on HTTP/2, which is how the live server ends a
	// download after 30 minutes.
	cuts map[int]int
	// alter[i] answers the i-th request instead of the replay.
	alter map[int]http.HandlerFunc
	// etag replaces the captured ETag; noETag sends none.
	etag   string
	noETag bool
	// h2 serves over HTTP/2 (TLS) instead of HTTP/1.1.
	h2 bool
	// timeout is the Config.Timeout of the client (default: 5s).
	timeout time.Duration
	// ignoreRange answers every request with the whole file, as a server or
	// proxy without range support does.
	ignoreRange bool

	// authCalls counts the token requests of the client.
	authCalls *int32

	t       *testing.T
	content []byte

	mu       sync.Mutex
	requests []*http.Request
}

func (s *replayServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	n := len(s.requests)
	s.requests = append(s.requests, r)
	s.mu.Unlock()

	if s.h2 != (r.ProtoMajor == 2) {
		s.t.Errorf("request %d arrived over %s", n, r.Proto)
	}
	if alter := s.alter[n]; alter != nil {
		alter(w, r)
		return
	}

	size := int64(len(s.content))
	status := http.StatusOK
	body := s.content
	header := http.Header{}

	var offset int64
	rangeHeader := r.Header.Get("Range")
	ranged := rangeHeader != "" && !s.ignoreRange
	if ranged {
		if _, err := fmt.Sscanf(rangeHeader, "bytes=%d-", &offset); err != nil {
			s.t.Errorf("unexpected Range header %q", rangeHeader)
		}
		// A stale If-Range makes the server ignore the range.
		if ifRange := r.Header.Get("If-Range"); ifRange != "" && ifRange != s.etag {
			ranged = false
		}
	}

	switch {
	case ranged && offset >= size:
		status = http.StatusRequestedRangeNotSatisfiable
		body = nil
		header.Set("Accept-Ranges", "bytes")
		header.Set("Content-Range", "bytes */"+strconv.FormatInt(size, 10))
	case ranged:
		status = http.StatusPartialContent
		body = s.content[offset:]
		header.Set("Content-Type", "application/octet-stream")
		header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", offset, size-1, size))
	default:
		header.Set("Content-Type", "application/octet-stream")
		header.Set("Accept-Ranges", "bytes")
	}
	if status != http.StatusRequestedRangeNotSatisfiable && !s.noETag {
		header.Set("Etag", s.etag)
	}
	header.Set("Content-Length", strconv.Itoa(len(body)))

	cut, broken := s.cuts[n]
	switch {
	case !broken:
		for k, v := range header {
			w.Header()[k] = v
		}
		w.WriteHeader(status)
		_, _ = w.Write(body)
	case s.h2:
		for k, v := range header {
			w.Header()[k] = v
		}
		w.WriteHeader(status)
		_, _ = w.Write(body[:cut])
		w.(http.Flusher).Flush()
		// Aborting the handler resets the HTTP/2 stream.
		panic(http.ErrAbortHandler)
	default:
		rawResponse(s.t, w, status, header, body[:cut])
	}
}

// rawResponse writes an HTTP/1.1 response by hand and closes the connection,
// so a test decides how the body is framed and where it ends.
func rawResponse(t *testing.T, w http.ResponseWriter, status int, header http.Header, body []byte) {
	writeRaw(t, w, status, header, body, false)
}

// rawResponseKeptOpen is rawResponse with the connection left open until the
// test ends: a server that sent what it had and neither ends nor breaks the
// stream.
func rawResponseKeptOpen(t *testing.T, w http.ResponseWriter, status int, header http.Header, body []byte) {
	writeRaw(t, w, status, header, body, true)
}

func writeRaw(t *testing.T, w http.ResponseWriter, status int, header http.Header, body []byte, keepOpen bool) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		t.Error("response writer does not support hijacking")
		return
	}
	conn, buf, err := hj.Hijack()
	if err != nil {
		t.Errorf("hijack: %v", err)
		return
	}
	_, _ = fmt.Fprintf(buf, "HTTP/1.1 %d %s\r\n", status, http.StatusText(status))
	_ = header.Write(buf)
	_, _ = buf.WriteString("\r\n")
	_, _ = buf.Write(body)
	_ = buf.Flush()
	if keepOpen {
		t.Cleanup(func() { _ = conn.Close() })
		return
	}
	_ = conn.Close()
}

// chunked frames data as one chunk of a chunked body, with or without the
// chunk that ends the body.
func chunked(data []byte, terminated bool) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "%x\r\n", len(data))
	b.Write(data)
	b.WriteString("\r\n")
	if terminated {
		b.WriteString("0\r\n\r\n")
	}
	return b.Bytes()
}

func (s *replayServer) request(i int) *http.Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	if i >= len(s.requests) {
		s.t.Fatalf("request %d was never sent (%d requests seen)", i, len(s.requests))
	}
	return s.requests[i]
}

func (s *replayServer) requestCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.requests)
}

// newReplayClient starts replay (nil for the plain captured behaviour) and a
// client talking to it.
func newReplayClient(t *testing.T, replay *replayServer) (*Client, *replayServer) {
	t.Helper()
	authServer, authCalls := newAuthServer(3600)
	t.Cleanup(authServer.Close)

	if replay == nil {
		replay = &replayServer{}
	}
	replay.authCalls = authCalls
	replay.t = t
	replay.content = recordedDownload(t)
	if replay.etag == "" {
		replay.etag = capturedETag
	}

	apiServer := httptest.NewUnstartedServer(replay)
	if replay.h2 {
		apiServer.EnableHTTP2 = true
		apiServer.StartTLS()
	} else {
		apiServer.Start()
	}
	t.Cleanup(apiServer.Close)

	if replay.timeout == 0 {
		replay.timeout = 5 * time.Second
	}
	client := newTestClientWithTimeout(t, apiServer.URL, authServer.URL, replay.timeout)
	if replay.h2 {
		client.downloadHTTP.Transport = apiServer.Client().Transport
	}
	return client, replay
}

// eachProtocol runs a test over HTTP/1.1 and over HTTP/2, the protocol the
// live server speaks.
func eachProtocol(t *testing.T, run func(t *testing.T, h2 bool)) {
	t.Run("HTTP1", func(t *testing.T) { run(t, false) })
	t.Run("HTTP2", func(t *testing.T) { run(t, true) })
}

// hashingDestination is the destination shape of a consumer that verifies the
// checksum while downloading: an io.MultiWriter of the data sink and a running
// hash, which cannot be rewound.
type hashingDestination struct {
	data bytes.Buffer
	hash hash.Hash
	w    io.Writer
}

func newHashingDestination() *hashingDestination {
	d := &hashingDestination{hash: sha1.New()}
	d.w = io.MultiWriter(&d.data, d.hash)
	return d
}

// prefilledDestination holds the first n bytes of content, as left by an
// earlier, incomplete download.
func prefilledDestination(t *testing.T, content []byte, n int) *hashingDestination {
	t.Helper()
	d := newHashingDestination()
	if _, err := d.Write(content[:n]); err != nil {
		t.Fatalf("prefill: %v", err)
	}
	return d
}

func (d *hashingDestination) Write(p []byte) (int, error) { return d.w.Write(p) }

func (d *hashingDestination) reset() error {
	d.data.Reset()
	d.hash.Reset()
	return nil
}

func (d *hashingDestination) checksum() string {
	return strings.ToUpper(hex.EncodeToString(d.hash.Sum(nil)))
}

// wantComplete fails unless d holds the recorded file and hashed every byte
// of it exactly once.
func (d *hashingDestination) wantComplete(t *testing.T, content []byte) {
	t.Helper()
	if !bytes.Equal(d.data.Bytes(), content) {
		t.Errorf("destination holds %d bytes that differ from the %d byte file", d.data.Len(), len(content))
	}
	if got := d.checksum(); got != capturedChecksum {
		t.Errorf("running checksum = %s, want %s", got, capturedChecksum)
	}
}

func wantRejected(t *testing.T, err error, status int, offset int64) *ResumeRejectedError {
	t.Helper()
	var rejected *ResumeRejectedError
	if !errors.As(err, &rejected) {
		t.Fatalf("expected *ResumeRejectedError, got %T: %v", err, err)
	}
	if rejected.StatusCode != status || rejected.Offset != offset {
		t.Errorf("rejected with status %d at offset %d, want status %d at offset %d: %v",
			rejected.StatusCode, rejected.Offset, status, offset, err)
	}
	var interrupted *DownloadInterruptedError
	if errors.As(err, &interrupted) {
		t.Errorf("a rejected resume must not be reported as resumable: %v", err)
	}
	return rejected
}

func wantInterrupted(t *testing.T, err error) *DownloadInterruptedError {
	t.Helper()
	var interrupted *DownloadInterruptedError
	if !errors.As(err, &interrupted) {
		t.Fatalf("expected *DownloadInterruptedError, got %T: %v", err, err)
	}
	return interrupted
}

func wantDestinationError(t *testing.T, err, cause error) {
	t.Helper()
	var failed *DestinationError
	if !errors.As(err, &failed) {
		t.Fatalf("expected *DestinationError, got %T: %v", err, err)
	}
	if !errors.Is(err, cause) {
		t.Errorf("cause %v is not reachable: %v", cause, err)
	}
	var interrupted *DownloadInterruptedError
	if errors.As(err, &interrupted) {
		t.Errorf("a failed destination must not be reported as resumable: %v", err)
	}
}

// --- broken streams ---------------------------------------------------------

// TestDownloadResumesBrokenStream verifies that a stream cut twice is
// continued with range requests from the last byte written, so a destination
// that hashes while writing sees every byte once and ends with the published
// checksum. The cuts are not captured: the live server only cuts after 30
// minutes.
func TestDownloadResumesBrokenStream(t *testing.T) {
	eachProtocol(t, func(t *testing.T, h2 bool) {
		client, replay := newReplayClient(t, &replayServer{h2: h2, cuts: map[int]int{0: 150000, 1: 100000}})

		dst := newHashingDestination()
		var progress []int64
		res, err := client.DownloadFileResumable(context.Background(), 20, 470, 7850, dst, &DownloadOptions{
			Progress: func(written, total int64) {
				if total != capturedSize {
					t.Errorf("progress total = %d, want %d", total, capturedSize)
				}
				if written != int64(dst.data.Len()) {
					t.Errorf("progress reports %d bytes, destination holds %d", written, dst.data.Len())
				}
				progress = append(progress, written)
			},
		})
		if err != nil {
			t.Fatalf("DownloadFileResumable: %v", err)
		}

		dst.wantComplete(t, replay.content)
		if res.Size != capturedSize || res.ETag != capturedETag || res.Resumes != 2 || res.Restarted {
			t.Errorf("result = %+v, want size %d, the captured ETag, 2 resumes, no restart", *res, capturedSize)
		}

		if got := replay.requestCount(); got != 3 {
			t.Fatalf("requests = %d, want 3", got)
		}
		if h := replay.request(0).Header; h.Get("Range") != "" || h.Get("If-Range") != "" {
			t.Errorf("first request carried Range %q / If-Range %q", h.Get("Range"), h.Get("If-Range"))
		}
		for i, want := range []string{"bytes=150000-", "bytes=250000-"} {
			h := replay.request(i + 1).Header
			if got := h.Get("Range"); got != want {
				t.Errorf("request %d Range = %q, want %q", i+1, got, want)
			}
			if got := h.Get("If-Range"); got != capturedETag {
				t.Errorf("request %d If-Range = %q, want the captured ETag", i+1, got)
			}
		}
		// Byte offsets refer to the stored file, so no request may invite a
		// compressed body.
		for i := range 3 {
			if got := replay.request(i).Header.Get("Accept-Encoding"); got != "identity" {
				t.Errorf("request %d Accept-Encoding = %q, want identity", i, got)
			}
		}

		for i := 1; i < len(progress); i++ {
			if progress[i] < progress[i-1] {
				t.Fatalf("progress went backwards across a resume: %d after %d", progress[i], progress[i-1])
			}
		}
		if len(progress) == 0 || progress[len(progress)-1] != capturedSize {
			t.Errorf("progress did not end at the file size %d", capturedSize)
		}
	})
}

// TestDownloadInterruptedThenContinued verifies that an exhausted retry policy
// reports where the download stopped, and that a second call given that
// offset and ETag completes the same destination.
func TestDownloadInterruptedThenContinued(t *testing.T) {
	eachProtocol(t, func(t *testing.T, h2 bool) {
		client, replay := newReplayClient(t, &replayServer{h2: h2, cuts: map[int]int{0: 150000, 1: 100000}})
		client.config.MaxRetries = 1
		client.config.MaxResumes = -1 // every broken stream counts

		dst := newHashingDestination()
		_, err := client.DownloadFileResumable(context.Background(), 20, 470, 7850, dst, nil)
		interrupted := wantInterrupted(t, err)
		if interrupted.Offset != 250000 || interrupted.Size != capturedSize || interrupted.ETag != capturedETag {
			t.Errorf("interrupted = offset %d size %d ETag %s, want 250000, %d and the captured ETag",
				interrupted.Offset, interrupted.Size, interrupted.ETag, capturedSize)
		}
		if interrupted.Elapsed <= 0 {
			t.Errorf("elapsed = %s, want a positive duration", interrupted.Elapsed)
		}
		if int64(dst.data.Len()) != interrupted.Offset {
			t.Fatalf("destination holds %d bytes, error reports offset %d", dst.data.Len(), interrupted.Offset)
		}
		if !h2 && !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("cause of the interruption is not reachable: %v", err)
		}

		res, err := client.DownloadFileResumable(context.Background(), 20, 470, 7850, dst, &DownloadOptions{
			Offset: interrupted.Offset,
			ETag:   interrupted.ETag,
		})
		if err != nil {
			t.Fatalf("continuing call: %v", err)
		}
		if res.Size != capturedSize || res.Resumes != 1 || res.Restarted {
			t.Errorf("result = %+v, want size %d, 1 resume, no restart", *res, capturedSize)
		}
		if h := replay.request(2).Header; h.Get("Range") != "bytes=250000-" || h.Get("If-Range") != capturedETag {
			t.Errorf("continuing request carried Range %q / If-Range %q", h.Get("Range"), h.Get("If-Range"))
		}
		dst.wantComplete(t, replay.content)
	})
}

// TestDownloadRetryBudget verifies that a broken stream which delivered data
// does not use up Config.MaxRetries, and that Config.MaxResumes bounds how
// often that may happen.
func TestDownloadRetryBudget(t *testing.T) {
	cuts := map[int]int{0: 50000, 1: 50000, 2: 50000, 3: 50000, 4: 50000}

	t.Run("progress does not count against MaxRetries", func(t *testing.T) {
		client, replay := newReplayClient(t, &replayServer{cuts: cuts})
		client.config.MaxRetries = -1 // no retries at all

		dst := newHashingDestination()
		res, err := client.DownloadFileResumable(context.Background(), 20, 470, 7850, dst, nil)
		if err != nil {
			t.Fatalf("DownloadFileResumable: %v", err)
		}
		if res.Resumes != 5 {
			t.Errorf("resumes = %d, want 5", res.Resumes)
		}
		dst.wantComplete(t, replay.content)
	})

	t.Run("MaxResumes bounds the continuations", func(t *testing.T) {
		client, replay := newReplayClient(t, &replayServer{cuts: cuts})
		client.config.MaxRetries = -1
		client.config.MaxResumes = 2

		dst := newHashingDestination()
		_, err := client.DownloadFileResumable(context.Background(), 20, 470, 7850, dst, nil)
		interrupted := wantInterrupted(t, err)
		if interrupted.Offset != 150000 || dst.data.Len() != 150000 {
			t.Errorf("interrupted at %d with %d bytes written, want 150000", interrupted.Offset, dst.data.Len())
		}
		if got := replay.requestCount(); got != 3 {
			t.Errorf("requests = %d, want 3 (the first stream and 2 continuations)", got)
		}
	})

	t.Run("streams without data use up MaxRetries", func(t *testing.T) {
		client, replay := newReplayClient(t, &replayServer{cuts: map[int]int{0: 50000, 1: 0, 2: 0, 3: 0}})
		client.config.MaxRetries = 2

		dst := newHashingDestination()
		_, err := client.DownloadFileResumable(context.Background(), 20, 470, 7850, dst, nil)
		interrupted := wantInterrupted(t, err)
		if interrupted.Offset != 50000 {
			t.Errorf("interrupted at %d, want 50000", interrupted.Offset)
		}
		if got := replay.requestCount(); got != 4 {
			t.Errorf("requests = %d, want 4 (one with data, then 3 attempts without)", got)
		}
	})

	t.Run("negative MaxRetries means one attempt", func(t *testing.T) {
		client, replay := newReplayClient(t, &replayServer{alter: map[int]http.HandlerFunc{
			0: func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) },
		}})
		client.config.MaxRetries = -1

		err := client.DownloadFile(context.Background(), 20, 470, 7850, newHashingDestination())
		if err == nil || !strings.Contains(err.Error(), "failed after 1 attempt(s): unexpected status 503") {
			t.Errorf("error = %v, want the 503 after 1 attempt", err)
		}
		if got := replay.requestCount(); got != 1 {
			t.Errorf("requests = %d, want 1", got)
		}
	})
}

// TestDownloadTimeoutIsNotATransferLimit verifies that Config.Timeout does not
// cut a download that takes longer than it while data keeps arriving, and
// that a stream which goes silent for that long is cut and continued.
func TestDownloadTimeoutIsNotATransferLimit(t *testing.T) {
	t.Run("slow but steady stream completes in one request", func(t *testing.T) {
		// Four pieces 400 ms apart: the transfer takes 1.2 s or more, the
		// longest gap without data is 400 ms, the timeout 1 s.
		const timeout = time.Second
		client, replay := newReplayClient(t, &replayServer{timeout: timeout, alter: map[int]http.HandlerFunc{
			0: func(w http.ResponseWriter, _ *http.Request) {
				content := recordedDownload(t)
				w.Header().Set("Etag", capturedETag)
				w.Header().Set("Content-Length", strconv.Itoa(len(content)))
				const pieces = 4
				for i := range pieces {
					if i > 0 {
						time.Sleep(400 * time.Millisecond)
					}
					_, _ = w.Write(content[i*len(content)/pieces : (i+1)*len(content)/pieces])
					w.(http.Flusher).Flush()
				}
			},
		}})

		dst := newHashingDestination()
		start := time.Now()
		res, err := client.DownloadFileResumable(context.Background(), 20, 470, 7850, dst, nil)
		if err != nil {
			t.Fatalf("DownloadFileResumable: %v", err)
		}
		if elapsed := time.Since(start); elapsed <= timeout {
			t.Fatalf("transfer took %s, the test needs it to outlast the %s timeout", elapsed, timeout)
		}
		if res.Resumes != 0 || replay.requestCount() != 1 {
			t.Errorf("resumes = %d, requests = %d: the transfer was cut", res.Resumes, replay.requestCount())
		}
		dst.wantComplete(t, replay.content)
	})

	t.Run("stalled stream is cut and continued on another connection", func(t *testing.T) {
		eachProtocol(t, func(t *testing.T, h2 bool) {
			client, replay := newReplayClient(t, &replayServer{h2: h2, timeout: 300 * time.Millisecond, alter: map[int]http.HandlerFunc{
				0: func(w http.ResponseWriter, r *http.Request) {
					content := recordedDownload(t)
					w.Header().Set("Etag", capturedETag)
					w.Header().Set("Content-Length", strconv.Itoa(len(content)))
					_, _ = w.Write(content[:100000])
					w.(http.Flusher).Flush()
					<-r.Context().Done() // silent until the client gives up
				},
			}})

			dst := newHashingDestination()
			res, err := client.DownloadFileResumable(context.Background(), 20, 470, 7850, dst, nil)
			if err != nil {
				t.Fatalf("DownloadFileResumable: %v", err)
			}
			if res.Resumes != 1 {
				t.Errorf("resumes = %d, want 1", res.Resumes)
			}
			if got := replay.request(1).Header.Get("Range"); got != "bytes=100000-" {
				t.Errorf("continuing Range = %q, want bytes=100000-", got)
			}
			// A connection that went silent may be dead: the next attempt
			// must not be multiplexed onto it.
			if stalled, next := replay.request(0).RemoteAddr, replay.request(1).RemoteAddr; stalled == next {
				t.Errorf("the continuation reused the stalled connection %s", stalled)
			}
			dst.wantComplete(t, replay.content)
		})
	})

	t.Run("a server that never answers is given up on", func(t *testing.T) {
		eachProtocol(t, func(t *testing.T, h2 bool) {
			silent := func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }
			client, replay := newReplayClient(t, &replayServer{h2: h2, timeout: 300 * time.Millisecond, alter: map[int]http.HandlerFunc{
				0: silent, 1: silent,
			}})
			client.config.MaxRetries = 1

			err := client.DownloadFile(context.Background(), 20, 470, 7850, newHashingDestination())
			if err == nil || !strings.Contains(err.Error(), "no data received for 300ms") {
				t.Fatalf("expected the stall to be reported, got %v", err)
			}
			if got := replay.requestCount(); got != 2 {
				t.Errorf("requests = %d, want 2", got)
			}
		})
	})

	t.Run("time the destination takes does not count", func(t *testing.T) {
		const offset = 406000
		client, replay := newReplayClient(t, &replayServer{timeout: 300 * time.Millisecond})
		dst := prefilledDestination(t, replay.content, offset)
		slow := &slowWriter{w: dst, delay: 600 * time.Millisecond}

		// The stale ETag makes the server send the whole file: both the
		// reset and the first write then take twice the timeout.
		res, err := client.DownloadFileResumable(context.Background(), 20, 470, 7850, slow, &DownloadOptions{
			Offset: offset,
			ETag:   capturedStaleETag,
			Restart: func() error {
				time.Sleep(600 * time.Millisecond)
				return dst.reset()
			},
		})
		if err != nil {
			t.Fatalf("DownloadFileResumable: %v", err)
		}
		if !res.Restarted || replay.requestCount() != 1 {
			t.Errorf("result = %+v after %d requests: a slow destination was taken for a stalled server", *res, replay.requestCount())
		}
		dst.wantComplete(t, replay.content)
	})

	t.Run("a stream that never ends after its last byte is not waited for", func(t *testing.T) {
		// Config.Timeout is 5 s here: waiting for the end of the stream
		// would take that long.
		t.Run("announced length", func(t *testing.T) {
			client, replay := newReplayClient(t, &replayServer{h2: true, alter: map[int]http.HandlerFunc{
				0: func(w http.ResponseWriter, r *http.Request) {
					content := recordedDownload(t)
					w.Header().Set("Etag", capturedETag)
					w.Header().Set("Content-Length", strconv.Itoa(len(content)))
					_, _ = w.Write(content)
					w.(http.Flusher).Flush()
					<-r.Context().Done()
				},
			}})
			dst := newHashingDestination()

			start := time.Now()
			if _, err := client.DownloadFileResumable(context.Background(), 20, 470, 7850, dst, nil); err != nil {
				t.Fatalf("DownloadFileResumable: %v", err)
			}
			if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
				t.Errorf("call took %s: it waited for the stream to end", elapsed)
			}
			dst.wantComplete(t, replay.content)
		})

		// Without a Content-Length one read looks for surplus bytes; it is
		// given a second, not the whole timeout.
		t.Run("chunked range", func(t *testing.T) {
			const offset = 406000
			client, replay := newReplayClient(t, &replayServer{alter: map[int]http.HandlerFunc{
				0: func(w http.ResponseWriter, _ *http.Request) {
					header := http.Header{
						"Etag":              {capturedETag},
						"Content-Range":     {"bytes 406000-406623/406624"},
						"Transfer-Encoding": {"chunked"},
					}
					rawResponseKeptOpen(t, w, http.StatusPartialContent, header, chunked(recordedDownload(t)[offset:], false))
				},
			}})
			dst := prefilledDestination(t, replay.content, offset)

			start := time.Now()
			_, err := client.DownloadFileResumable(context.Background(), 20, 470, 7850, dst, &DownloadOptions{Offset: offset, ETag: capturedETag})
			if err != nil {
				t.Fatalf("DownloadFileResumable: %v", err)
			}
			if elapsed := time.Since(start); elapsed > 3*time.Second {
				t.Errorf("call took %s: the look for surplus bytes used the whole timeout", elapsed)
			}
			dst.wantComplete(t, replay.content)
		})
	})
}

// slowWriter takes delay for its first write.
type slowWriter struct {
	w     io.Writer
	delay time.Duration
	done  bool
}

func (s *slowWriter) Write(p []byte) (int, error) {
	if !s.done {
		s.done = true
		time.Sleep(s.delay)
	}
	return s.w.Write(p)
}

// TestDownloadCancelledMidStream verifies that a cancelled download reports
// the bytes the destination holds and keeps the cancellation reachable. The
// server holds the stream open after 150000 bytes so that the cancellation,
// issued once 100000 bytes are written, always meets a pending read.
func TestDownloadCancelledMidStream(t *testing.T) {
	client, replay := newReplayClient(t, &replayServer{alter: map[int]http.HandlerFunc{
		0: func(w http.ResponseWriter, r *http.Request) {
			content := recordedDownload(t)
			w.Header().Set("Etag", capturedETag)
			w.Header().Set("Content-Length", strconv.Itoa(len(content)))
			_, _ = w.Write(content[:150000])
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		},
	}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dst := newHashingDestination()
	_, err := client.DownloadFileResumable(ctx, 20, 470, 7850, dst, &DownloadOptions{
		Progress: func(written, _ int64) {
			if written >= 100000 {
				cancel()
			}
		},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected the cancellation, got %v", err)
	}
	interrupted := wantInterrupted(t, err)
	if interrupted.Offset != int64(dst.data.Len()) || interrupted.Offset < 100000 || interrupted.Offset > 150000 {
		t.Errorf("interrupted at %d, destination holds %d", interrupted.Offset, dst.data.Len())
	}
	if interrupted.ETag != capturedETag || interrupted.Size != capturedSize {
		t.Errorf("interrupted = size %d ETag %s", interrupted.Size, interrupted.ETag)
	}
	if !bytes.Equal(dst.data.Bytes(), replay.content[:dst.data.Len()]) {
		t.Error("destination is not a prefix of the file")
	}
	if got := replay.requestCount(); got != 1 {
		t.Errorf("requests = %d, want 1 (a cancelled download is not retried)", got)
	}
}

// --- continuing across calls ------------------------------------------------

// TestDownloadResumeAcrossCalls replays the captured exchange that continued
// at byte 406000 with a matching If-Range and got the last 624 bytes.
func TestDownloadResumeAcrossCalls(t *testing.T) {
	const offset = 406000
	client, replay := newReplayClient(t, nil)

	dst := prefilledDestination(t, replay.content, offset)
	res, err := client.DownloadFileResumable(context.Background(), 20, 470, 7850, dst, &DownloadOptions{
		Offset:  offset,
		ETag:    capturedETag,
		Restart: func() error { t.Error("Restart called although the range was served"); return nil },
	})
	if err != nil {
		t.Fatalf("DownloadFileResumable: %v", err)
	}
	if res.Size != capturedSize || res.Resumes != 1 || res.Restarted {
		t.Errorf("result = %+v", *res)
	}
	if got := dst.data.Len() - offset; got != 624 {
		t.Errorf("call appended %d bytes, want the captured 624", got)
	}
	dst.wantComplete(t, replay.content)
}

// TestDownloadResumeWithStaleETag replays the captured exchange in which
// If-Range no longer matched and the server sent the whole file with 200: the
// whole file must never be appended to the bytes the destination holds.
func TestDownloadResumeWithStaleETag(t *testing.T) {
	const offset = 406000
	opts := func() *DownloadOptions { return &DownloadOptions{Offset: offset, ETag: capturedStaleETag} }

	t.Run("without Restart the call is rejected and the destination untouched", func(t *testing.T) {
		client, replay := newReplayClient(t, nil)
		dst := prefilledDestination(t, replay.content, offset)

		_, err := client.DownloadFileResumable(context.Background(), 20, 470, 7850, dst, opts())
		rejected := wantRejected(t, err, http.StatusOK, offset)
		if rejected.Size != capturedSize || rejected.ETag != capturedETag {
			t.Errorf("rejected = %+v", *rejected)
		}
		if dst.data.Len() != offset {
			t.Errorf("destination holds %d bytes, want the untouched %d", dst.data.Len(), offset)
		}
		if got := replay.requestCount(); got != 1 {
			t.Errorf("requests = %d, want 1 (a rejected resume is not retried)", got)
		}
		if h := replay.request(0).Header; h.Get("If-Range") != capturedStaleETag {
			t.Errorf("If-Range = %q, want the stale ETag", h.Get("If-Range"))
		}
	})

	t.Run("with Restart the destination is reset and gets the whole file", func(t *testing.T) {
		client, replay := newReplayClient(t, nil)
		dst := prefilledDestination(t, replay.content, offset)

		restarts := 0
		o := opts()
		o.Restart = func() error {
			restarts++
			return dst.reset()
		}
		res, err := client.DownloadFileResumable(context.Background(), 20, 470, 7850, dst, o)
		if err != nil {
			t.Fatalf("DownloadFileResumable: %v", err)
		}
		if restarts != 1 || !res.Restarted || res.Resumes != 0 || res.ETag != capturedETag {
			t.Errorf("restarts = %d, result = %+v", restarts, *res)
		}
		dst.wantComplete(t, replay.content)
	})

	t.Run("a file is rewound and truncated", func(t *testing.T) {
		client, replay := newReplayClient(t, nil)
		file, err := os.CreateTemp(t.TempDir(), "bdds-download-*.zip")
		if err != nil {
			t.Fatalf("CreateTemp: %v", err)
		}
		defer func() { _ = file.Close() }()
		if _, err := file.Write(replay.content[:offset]); err != nil {
			t.Fatalf("prefill: %v", err)
		}

		res, err := client.DownloadFileResumable(context.Background(), 20, 470, 7850, file, opts())
		if err != nil {
			t.Fatalf("DownloadFileResumable: %v", err)
		}
		if !res.Restarted {
			t.Errorf("result = %+v, want a restart", *res)
		}
		got, err := os.ReadFile(file.Name())
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}
		if !bytes.Equal(got, replay.content) {
			t.Errorf("file holds %d bytes that differ from the %d byte file", len(got), len(replay.content))
		}
	})

	t.Run("a failing Restart ends the download with the destination unknown", func(t *testing.T) {
		client, replay := newReplayClient(t, nil)
		dst := prefilledDestination(t, replay.content, offset)

		errRestart := errors.New("truncate failed")
		o := opts()
		o.Restart = func() error { return errRestart }
		_, err := client.DownloadFileResumable(context.Background(), 20, 470, 7850, dst, o)
		wantDestinationError(t, err, errRestart)
		if dst.data.Len() != offset {
			t.Errorf("destination holds %d bytes: the new file was written after a failed restart", dst.data.Len())
		}
		if got := replay.requestCount(); got != 1 {
			t.Errorf("requests = %d, want 1 (a failed restart is not retried)", got)
		}
	})

	t.Run("a destination that seeks but cannot truncate is rejected untouched", func(t *testing.T) {
		client, replay := newReplayClient(t, nil)
		dst := &seekOnlyWriter{}
		if _, err := dst.Write(replay.content[:offset]); err != nil {
			t.Fatalf("prefill: %v", err)
		}

		_, err := client.DownloadFileResumable(context.Background(), 20, 470, 7850, dst, opts())
		_ = wantRejected(t, err, http.StatusOK, offset)
		if dst.seeks != 0 || dst.buf.Len() != offset {
			t.Errorf("destination was touched: %d seeks, %d bytes", dst.seeks, dst.buf.Len())
		}
	})
}

// seekOnlyWriter can be rewound but not truncated: overwriting it from the
// start with a shorter file would leave the tail of the old data in place.
type seekOnlyWriter struct {
	buf   bytes.Buffer
	seeks int
}

func (w *seekOnlyWriter) Write(p []byte) (int, error) { return w.buf.Write(p) }

func (w *seekOnlyWriter) Seek(offset int64, _ int) (int64, error) {
	w.seeks++
	return offset, nil
}

// TestDownloadResetThenNoData verifies that once the destination was reset,
// a failure reports what it holds now - nothing - instead of leaving the
// caller with the offset it passed in. Not captured: the whole-file answer to
// the stale If-Range is, the stream that breaks before its first byte is not.
func TestDownloadResetThenNoData(t *testing.T) {
	const offset = 406000
	everyStream := map[int]int{0: 0, 1: 0, 2: 0, 3: 0}

	check := func(t *testing.T, err error, replay *replayServer) {
		t.Helper()
		interrupted := wantInterrupted(t, err)
		if interrupted.Offset != 0 || interrupted.ETag != capturedETag || interrupted.Size != capturedSize {
			t.Errorf("interrupted = offset %d size %d ETag %s, want offset 0 of the file now on the server",
				interrupted.Offset, interrupted.Size, interrupted.ETag)
		}
		if got := replay.requestCount(); got != 4 {
			t.Errorf("requests = %d, want 4", got)
		}
	}

	t.Run("Restart callback", func(t *testing.T) {
		client, replay := newReplayClient(t, &replayServer{cuts: everyStream})
		dst := prefilledDestination(t, replay.content, offset)

		_, err := client.DownloadFileResumable(context.Background(), 20, 470, 7850, dst, &DownloadOptions{
			Offset:  offset,
			ETag:    capturedStaleETag,
			Restart: dst.reset,
		})
		check(t, err, replay)
		if dst.data.Len() != 0 {
			t.Errorf("destination holds %d bytes after the reset", dst.data.Len())
		}
	})

	t.Run("file", func(t *testing.T) {
		client, replay := newReplayClient(t, &replayServer{cuts: everyStream})
		file, err := os.CreateTemp(t.TempDir(), "bdds-download-*.zip")
		if err != nil {
			t.Fatalf("CreateTemp: %v", err)
		}
		defer func() { _ = file.Close() }()
		if _, err := file.Write(replay.content[:offset]); err != nil {
			t.Fatalf("prefill: %v", err)
		}

		_, err = client.DownloadFileResumable(context.Background(), 20, 470, 7850, file, &DownloadOptions{
			Offset: offset,
			ETag:   capturedStaleETag,
		})
		check(t, err, replay)
		if info, err := file.Stat(); err != nil || info.Size() != 0 {
			t.Errorf("file size after the reset = %v (%v), want 0", info.Size(), err)
		}
	})
}

// --- a destination that is already complete ---------------------------------

// TestDownloadAlreadyComplete covers a destination that holds as many bytes
// as the file has. The 416 for a range starting at the file size is captured,
// as are both answers to the request for the last byte under If-Range.
func TestDownloadAlreadyComplete(t *testing.T) {
	t.Run("with the ETag the last byte is requested to prove the file is unchanged", func(t *testing.T) {
		client, replay := newReplayClient(t, nil)
		dst := prefilledDestination(t, replay.content, capturedSize)

		res, err := client.DownloadFileResumable(context.Background(), 20, 470, 7850, dst, &DownloadOptions{
			Offset:  capturedSize,
			ETag:    capturedETag,
			Restart: func() error { t.Error("Restart called for an unchanged file"); return nil },
		})
		if err != nil {
			t.Fatalf("DownloadFileResumable: %v", err)
		}
		if res.Size != capturedSize || res.ETag != capturedETag || res.Resumes != 0 || res.Restarted {
			t.Errorf("result = %+v", *res)
		}
		dst.wantComplete(t, replay.content)
		if got := replay.requestCount(); got != 2 {
			t.Fatalf("requests = %d, want 2", got)
		}
		if h := replay.request(0).Header; h.Get("Range") != "bytes=406624-" {
			t.Errorf("first Range = %q", h.Get("Range"))
		}
		if h := replay.request(1).Header; h.Get("Range") != "bytes=406623-" || h.Get("If-Range") != capturedETag {
			t.Errorf("proving request carried Range %q / If-Range %q", h.Get("Range"), h.Get("If-Range"))
		}
	})

	t.Run("with a stale ETag the replaced file is downloaded", func(t *testing.T) {
		client, replay := newReplayClient(t, nil)
		dst := prefilledDestination(t, replay.content, capturedSize)

		res, err := client.DownloadFileResumable(context.Background(), 20, 470, 7850, dst, &DownloadOptions{
			Offset:  capturedSize,
			ETag:    capturedStaleETag,
			Restart: dst.reset,
		})
		if err != nil {
			t.Fatalf("DownloadFileResumable: %v", err)
		}
		if !res.Restarted || res.ETag != capturedETag {
			t.Errorf("result = %+v, want a restart with the current ETag", *res)
		}
		dst.wantComplete(t, replay.content)
	})

	// Not captured: the proving request is altered or made to fail by hand.
	t.Run("an answer to the proving request that is not the proof is rejected", func(t *testing.T) {
		for name, header := range map[string]http.Header{
			"ETag of another file": {"Etag": {capturedStaleETag}, "Content-Range": {"bytes 406623-406623/406624"}, "Content-Length": {"1"}},
			"another range":        {"Etag": {capturedETag}, "Content-Range": {"bytes 406000-406623/406624"}, "Content-Length": {"624"}},
			"another total":        {"Etag": {capturedETag}, "Content-Range": {"bytes 406623-406699/406700"}, "Content-Length": {"77"}},
		} {
			t.Run(name, func(t *testing.T) {
				client, replay := newReplayClient(t, &replayServer{alter: map[int]http.HandlerFunc{
					1: func(w http.ResponseWriter, _ *http.Request) {
						rawResponse(t, w, http.StatusPartialContent, header, nil)
					},
				}})
				dst := prefilledDestination(t, replay.content, capturedSize)

				_, err := client.DownloadFileResumable(context.Background(), 20, 470, 7850, dst, &DownloadOptions{
					Offset: capturedSize,
					ETag:   capturedETag,
				})
				_ = wantRejected(t, err, http.StatusPartialContent, capturedSize)
				if dst.data.Len() != capturedSize {
					t.Errorf("destination holds %d bytes, want the untouched %d", dst.data.Len(), capturedSize)
				}
			})
		}
	})

	t.Run("a proving request that fails is an error, the destination untouched", func(t *testing.T) {
		client, replay := newReplayClient(t, nil)
		client.config.MaxRetries = -1
		client.downloadHTTP.Transport = &failingSecondRequest{}
		dst := prefilledDestination(t, replay.content, capturedSize)

		_, err := client.DownloadFileResumable(context.Background(), 20, 470, 7850, dst, &DownloadOptions{
			Offset: capturedSize,
			ETag:   capturedETag,
		})
		if !errors.Is(err, errConnectionLost) {
			t.Fatalf("expected the transport error, got %v", err)
		}
		var interrupted *DownloadInterruptedError
		var rejected *ResumeRejectedError
		if errors.As(err, &interrupted) || errors.As(err, &rejected) {
			t.Errorf("nothing was written or refused, yet the error is %T", err)
		}
		if dst.data.Len() != capturedSize {
			t.Errorf("destination holds %d bytes, want the untouched %d", dst.data.Len(), capturedSize)
		}
	})

	t.Run("a proving request that is never answered is cut and retried", func(t *testing.T) {
		eachProtocol(t, func(t *testing.T, h2 bool) {
			client, replay := newReplayClient(t, &replayServer{h2: h2, timeout: 300 * time.Millisecond, alter: map[int]http.HandlerFunc{
				1: func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() },
			}})
			dst := prefilledDestination(t, replay.content, capturedSize)

			res, err := client.DownloadFileResumable(context.Background(), 20, 470, 7850, dst, &DownloadOptions{
				Offset: capturedSize,
				ETag:   capturedETag,
			})
			if err != nil {
				t.Fatalf("DownloadFileResumable: %v", err)
			}
			if res.Size != capturedSize || res.Resumes != 0 {
				t.Errorf("result = %+v", *res)
			}
			// The 416, the silent proving request, then both again.
			if got := replay.requestCount(); got != 4 {
				t.Errorf("requests = %d, want 4", got)
			}
			dst.wantComplete(t, replay.content)
		})
	})

	t.Run("without an ETag the size alone decides", func(t *testing.T) {
		client, replay := newReplayClient(t, nil)
		dst := prefilledDestination(t, replay.content, capturedSize)

		res, err := client.DownloadFileResumable(context.Background(), 20, 470, 7850, dst, &DownloadOptions{Offset: capturedSize})
		if err != nil {
			t.Fatalf("DownloadFileResumable: %v", err)
		}
		if res.Size != capturedSize || res.ETag != "" {
			t.Errorf("result = %+v", *res)
		}
		if got := replay.requestCount(); got != 1 {
			t.Errorf("requests = %d, want 1", got)
		}
		dst.wantComplete(t, replay.content)
	})

	// Not captured: an offset beyond the size is assumed to be answered like
	// the captured offset equal to the size.
	t.Run("an offset beyond the file is rejected", func(t *testing.T) {
		client, replay := newReplayClient(t, nil)
		dst := newHashingDestination()

		_, err := client.DownloadFileResumable(context.Background(), 20, 470, 7850, dst, &DownloadOptions{
			Offset: capturedSize + 1,
			ETag:   capturedETag,
		})
		rejected := wantRejected(t, err, http.StatusRequestedRangeNotSatisfiable, capturedSize+1)
		if rejected.Size != capturedSize {
			t.Errorf("rejected size = %d, want %d", rejected.Size, capturedSize)
		}
		if dst.data.Len() != 0 || replay.requestCount() != 1 {
			t.Errorf("destination got %d bytes, %d requests", dst.data.Len(), replay.requestCount())
		}
	})

	// Not captured: the live server always announced the size.
	t.Run("a stream of unknown size that breaks after its last byte", func(t *testing.T) {
		client, replay := newReplayClient(t, &replayServer{alter: map[int]http.HandlerFunc{
			0: func(w http.ResponseWriter, _ *http.Request) {
				header := http.Header{"Etag": {capturedETag}, "Transfer-Encoding": {"chunked"}}
				rawResponse(t, w, http.StatusOK, header, chunked(recordedDownload(t), false))
			},
		}})
		dst := newHashingDestination()

		res, err := client.DownloadFileResumable(context.Background(), 20, 470, 7850, dst, nil)
		if err != nil {
			t.Fatalf("DownloadFileResumable: %v", err)
		}
		if res.Size != capturedSize || res.Resumes != 0 {
			t.Errorf("result = %+v", *res)
		}
		dst.wantComplete(t, replay.content)
		if got := replay.requestCount(); got != 3 {
			t.Errorf("requests = %d, want 3 (the file, the 416, the proving request)", got)
		}
	})

	// Not captured. An HTTP/2 stream that is reset after the last announced
	// byte delivered the whole file: with a single attempt allowed the call
	// must succeed instead of reporting an interruption at the file size.
	t.Run("an HTTP/2 stream reset after its last byte", func(t *testing.T) {
		client, replay := newReplayClient(t, &replayServer{h2: true, cuts: map[int]int{0: capturedSize}})
		client.config.MaxRetries = -1
		client.config.MaxResumes = -1
		dst := newHashingDestination()

		res, err := client.DownloadFileResumable(context.Background(), 20, 470, 7850, dst, nil)
		if err != nil {
			t.Fatalf("DownloadFileResumable: %v", err)
		}
		if res.Size != capturedSize || replay.requestCount() != 1 {
			t.Errorf("result = %+v after %d requests", *res, replay.requestCount())
		}
		dst.wantComplete(t, replay.content)
	})

	// Not captured. io.Reader allows the last bytes and the error to come
	// from the same Read; the transport below reports the end of the stream
	// that way, whatever the protocol.
	t.Run("a stream error delivered together with its last bytes", func(t *testing.T) {
		client, replay := newReplayClient(t, nil)
		client.config.MaxRetries = -1
		client.config.MaxResumes = -1
		client.downloadHTTP.Transport = failingEndTransport{}
		dst := newHashingDestination()

		res, err := client.DownloadFileResumable(context.Background(), 20, 470, 7850, dst, nil)
		if err != nil {
			t.Fatalf("DownloadFileResumable: %v", err)
		}
		if res.Size != capturedSize || replay.requestCount() != 1 {
			t.Errorf("result = %+v after %d requests", *res, replay.requestCount())
		}
		dst.wantComplete(t, replay.content)
	})
}

var errConnectionLost = errors.New("connection lost")

// failingSecondRequest lets the first request through and fails the second
// before any response.
type failingSecondRequest struct{ requests atomic.Int32 }

func (f *failingSecondRequest) RoundTrip(req *http.Request) (*http.Response, error) {
	if f.requests.Add(1) == 2 {
		return nil, errConnectionLost
	}
	return http.DefaultTransport.RoundTrip(req)
}

var errStreamReset = errors.New("stream error: INTERNAL_ERROR; received from peer")

// failingEndTransport hands out response bodies that return errStreamReset
// from the Read that delivers their last byte.
type failingEndTransport struct{}

func (failingEndTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err == nil {
		resp.Body = &failingEndBody{ReadCloser: resp.Body, left: resp.ContentLength}
	}
	return resp, err
}

type failingEndBody struct {
	io.ReadCloser
	left int64
}

func (b *failingEndBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.left -= int64(n)
	if b.left == 0 && n > 0 {
		return n, errStreamReset
	}
	return n, err
}

// --- answers that must not be trusted ---------------------------------------

// TestDownloadRejectsMismatchingRange verifies that a 206 which is not exactly
// the requested continuation of the known file is refused before a single
// byte is written. None of these answers is captured: each is the captured
// 206 for "bytes=406000-" with one header altered.
func TestDownloadRejectsMismatchingRange(t *testing.T) {
	const offset = 406000
	captured := func() http.Header {
		return http.Header{
			"Content-Type":   {"application/octet-stream"},
			"Etag":           {capturedETag},
			"Content-Range":  {"bytes 406000-406623/406624"},
			"Content-Length": {"624"},
		}
	}

	for name, alter := range map[string]func(h http.Header){
		"range starts before the offset":    func(h http.Header) { h.Set("Content-Range", "bytes 405999-406623/406624") },
		"range starts after the offset":     func(h http.Header) { h.Set("Content-Range", "bytes 406001-406623/406624") },
		"range ends before the file does":   func(h http.Header) { h.Set("Content-Range", "bytes 406000-406100/406624") },
		"total smaller than the offset":     func(h http.Header) { h.Set("Content-Range", "bytes 406000-406623/500") },
		"total unknown":                     func(h http.Header) { h.Set("Content-Range", "bytes 406000-406623/*") },
		"trailing garbage":                  func(h http.Header) { h.Set("Content-Range", "bytes 406000-406623/406624junk") },
		"other unit":                        func(h http.Header) { h.Set("Content-Range", "items 406000-406623/406624") },
		"no Content-Range":                  func(h http.Header) { h.Del("Content-Range") },
		"Content-Length differs from range": func(h http.Header) { h.Set("Content-Length", "600") },
		"ETag of another file":              func(h http.Header) { h.Set("Etag", capturedStaleETag) },
	} {
		t.Run(name, func(t *testing.T) {
			header := captured()
			alter(header)
			client, replay := newReplayClient(t, &replayServer{alter: map[int]http.HandlerFunc{
				0: func(w http.ResponseWriter, _ *http.Request) {
					length, err := strconv.Atoi(header.Get("Content-Length"))
					if err != nil {
						t.Errorf("Content-Length: %v", err)
					}
					rawResponse(t, w, http.StatusPartialContent, header, recordedDownload(t)[offset:offset+length])
				},
			}})
			dst := prefilledDestination(t, replay.content, offset)

			_, err := client.DownloadFileResumable(context.Background(), 20, 470, 7850, dst, &DownloadOptions{
				Offset: offset,
				ETag:   capturedETag,
			})
			_ = wantRejected(t, err, http.StatusPartialContent, offset)
			if dst.data.Len() != offset {
				t.Errorf("destination holds %d bytes, want the untouched %d", dst.data.Len(), offset)
			}
			if got := replay.requestCount(); got != 1 {
				t.Errorf("requests = %d, want 1", got)
			}
		})
	}
}

// TestDownloadRejectsChangedFileMidDownload verifies the checks that compare
// a 206 with what the first response of the same call said about the file.
// Not captured: the first stream is cut by hand and the continuation altered.
func TestDownloadRejectsChangedFileMidDownload(t *testing.T) {
	const cut = 150000
	rest := capturedSize - cut

	run := func(t *testing.T, replay *replayServer) (*hashingDestination, *replayServer, error) {
		t.Helper()
		replay.cuts = map[int]int{0: cut}
		client, replay := newReplayClient(t, replay)
		dst := newHashingDestination()
		_, err := client.DownloadFileResumable(context.Background(), 20, 470, 7850, dst, nil)
		return dst, replay, err
	}

	t.Run("total size changed", func(t *testing.T) {
		dst, _, err := run(t, &replayServer{alter: map[int]http.HandlerFunc{
			1: func(w http.ResponseWriter, _ *http.Request) {
				header := http.Header{
					"Etag":           {capturedETag},
					"Content-Range":  {fmt.Sprintf("bytes %d-%d/%d", cut, capturedSize+75, capturedSize+76)},
					"Content-Length": {strconv.Itoa(rest + 76)},
				}
				rawResponse(t, w, http.StatusPartialContent, header, recordedDownload(t)[cut:])
			},
		}})
		_ = wantRejected(t, err, http.StatusPartialContent, cut)
		if dst.data.Len() != cut {
			t.Errorf("destination holds %d bytes, want %d", dst.data.Len(), cut)
		}
	})

	t.Run("ETag changed", func(t *testing.T) {
		dst, _, err := run(t, &replayServer{alter: map[int]http.HandlerFunc{
			1: func(w http.ResponseWriter, _ *http.Request) {
				header := http.Header{
					"Etag":           {capturedStaleETag},
					"Content-Range":  {fmt.Sprintf("bytes %d-%d/%d", cut, capturedSize-1, capturedSize)},
					"Content-Length": {strconv.Itoa(rest)},
				}
				rawResponse(t, w, http.StatusPartialContent, header, recordedDownload(t)[cut:])
			},
		}})
		rejected := wantRejected(t, err, http.StatusPartialContent, cut)
		if rejected.ETag != capturedStaleETag {
			t.Errorf("rejected ETag = %s, want the one of the other file", rejected.ETag)
		}
		if dst.data.Len() != cut {
			t.Errorf("destination holds %d bytes, want %d", dst.data.Len(), cut)
		}
	})

	t.Run("more bytes than the announced range", func(t *testing.T) {
		dst, replay, err := run(t, &replayServer{alter: map[int]http.HandlerFunc{
			1: func(w http.ResponseWriter, _ *http.Request) {
				header := http.Header{
					"Etag":              {capturedETag},
					"Content-Range":     {fmt.Sprintf("bytes %d-%d/%d", cut, capturedSize-1, capturedSize)},
					"Transfer-Encoding": {"chunked"},
				}
				body := append(recordedDownload(t)[cut:], "surplus"...)
				rawResponse(t, w, http.StatusPartialContent, header, chunked(body, true))
			},
		}})
		_ = wantRejected(t, err, http.StatusPartialContent, capturedSize)
		if !bytes.Equal(dst.data.Bytes(), replay.content) {
			t.Errorf("destination holds %d bytes: the surplus was written", dst.data.Len())
		}
	})

	t.Run("fewer bytes than the announced range are continued", func(t *testing.T) {
		dst, replay, err := run(t, &replayServer{alter: map[int]http.HandlerFunc{
			1: func(w http.ResponseWriter, _ *http.Request) {
				header := http.Header{
					"Etag":              {capturedETag},
					"Content-Range":     {fmt.Sprintf("bytes %d-%d/%d", cut, capturedSize-1, capturedSize)},
					"Transfer-Encoding": {"chunked"},
				}
				// The body ends cleanly 100000 bytes into the range.
				rawResponse(t, w, http.StatusPartialContent, header, chunked(recordedDownload(t)[cut:cut+100000], true))
			},
		}})
		if err != nil {
			t.Fatalf("DownloadFileResumable: %v", err)
		}
		dst.wantComplete(t, replay.content)
		if got := replay.request(2).Header.Get("Range"); got != "bytes=250000-" {
			t.Errorf("third Range = %q, want bytes=250000-", got)
		}
	})
}

// TestDownloadRejectsUnrequestedRange verifies that a 206 answer to a request
// for the whole file is refused. Not captured.
func TestDownloadRejectsUnrequestedRange(t *testing.T) {
	client, replay := newReplayClient(t, &replayServer{alter: map[int]http.HandlerFunc{
		0: func(w http.ResponseWriter, _ *http.Request) {
			header := http.Header{
				"Etag":           {capturedETag},
				"Content-Range":  {"bytes 406000-406623/406624"},
				"Content-Length": {"624"},
			}
			rawResponse(t, w, http.StatusPartialContent, header, recordedDownload(t)[406000:])
		},
	}})
	dst := newHashingDestination()

	_, err := client.DownloadFileResumable(context.Background(), 20, 470, 7850, dst, nil)
	_ = wantRejected(t, err, http.StatusPartialContent, 0)
	if dst.data.Len() != 0 || replay.requestCount() != 1 {
		t.Errorf("destination got %d bytes, %d requests", dst.data.Len(), replay.requestCount())
	}
}

// TestDownloadRejectsEncodedBody verifies that a content-encoded answer is
// never written: its bytes are not the file's, and range offsets would not
// match them. Not captured: the live server sent no Content-Encoding.
func TestDownloadRejectsEncodedBody(t *testing.T) {
	const offset = 406000
	for _, tc := range []struct {
		name   string
		offset int
		status int
		header http.Header
	}{
		{"whole file", 0, http.StatusOK, http.Header{"Content-Length": {strconv.Itoa(capturedSize)}}},
		{"range", offset, http.StatusPartialContent, http.Header{"Content-Length": {"624"}, "Content-Range": {"bytes 406000-406623/406624"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.header.Set("Etag", capturedETag)
			tc.header.Set("Content-Encoding", "gzip")
			client, replay := newReplayClient(t, &replayServer{alter: map[int]http.HandlerFunc{
				0: func(w http.ResponseWriter, _ *http.Request) {
					rawResponse(t, w, tc.status, tc.header, recordedDownload(t)[tc.offset:])
				},
			}})
			dst := prefilledDestination(t, replay.content, tc.offset)

			_, err := client.DownloadFileResumable(context.Background(), 20, 470, 7850, dst, &DownloadOptions{
				Offset: int64(tc.offset),
				ETag:   capturedETag,
			})
			if err == nil || !strings.Contains(err.Error(), `Content-Encoding "gzip"`) {
				t.Fatalf("expected the encoded body to be refused, got %v", err)
			}
			if dst.data.Len() != tc.offset || replay.requestCount() != 1 {
				t.Errorf("destination holds %d bytes after %d requests, want the untouched %d after 1",
					dst.data.Len(), replay.requestCount(), tc.offset)
			}
		})
	}
}

// TestDownloadWithoutStrongETag verifies that a weak or missing ETag is never
// sent as If-Range, which only takes a strong validator, and that the
// download is still continued. Not captured: the live server sends a strong
// ETag. The 206 answer to a range request without If-Range is captured.
func TestDownloadWithoutStrongETag(t *testing.T) {
	for name, replay := range map[string]*replayServer{
		"weak ETag": {etag: "W/" + capturedETag},
		"no ETag":   {noETag: true},
	} {
		t.Run(name, func(t *testing.T) {
			replay.cuts = map[int]int{0: 150000}
			client, replay := newReplayClient(t, replay)
			dst := newHashingDestination()

			res, err := client.DownloadFileResumable(context.Background(), 20, 470, 7850, dst, nil)
			if err != nil {
				t.Fatalf("DownloadFileResumable: %v", err)
			}
			if res.Resumes != 1 {
				t.Errorf("resumes = %d, want 1", res.Resumes)
			}
			h := replay.request(1).Header
			if got := h.Get("Range"); got != "bytes=150000-" {
				t.Errorf("continuing Range = %q", got)
			}
			if _, sent := h["If-Range"]; sent {
				t.Errorf("If-Range %q sent without a strong ETag", h.Get("If-Range"))
			}
			dst.wantComplete(t, replay.content)
		})
	}
}

// --- failing destinations ---------------------------------------------------

var errDiskFull = errors.New("no space left on device")

// fullDisk accepts limit bytes and fails the write that crosses the limit
// after taking part of it, as a volume that runs full does.
type fullDisk struct {
	buf   bytes.Buffer
	limit int
}

func (f *fullDisk) Write(p []byte) (int, error) {
	if room := f.limit - f.buf.Len(); len(p) > room {
		f.buf.Write(p[:room])
		return room, errDiskFull
	}
	return f.buf.Write(p)
}

// shortWriter drops the end of one write without reporting an error.
type shortWriter struct {
	buf     bytes.Buffer
	dropped bool
}

func (s *shortWriter) Write(p []byte) (int, error) {
	if !s.dropped && s.buf.Len() > 50000 && len(p) > 10 {
		s.dropped = true
		return s.buf.Write(p[:10])
	}
	return s.buf.Write(p)
}

// TestDownloadDestinationFailureNotRetried verifies that a destination which
// fails after taking part of the file ends the download at once: what it
// holds is unknown, so neither a retry nor a resume offset may be offered.
func TestDownloadDestinationFailureNotRetried(t *testing.T) {
	t.Run("write error", func(t *testing.T) {
		client, replay := newReplayClient(t, nil)
		disk := &fullDisk{limit: 100000}

		err := client.DownloadFile(context.Background(), 20, 470, 7850, io.MultiWriter(disk, sha1.New()))
		wantDestinationError(t, err, errDiskFull)
		if disk.buf.Len() != disk.limit {
			t.Fatalf("destination took %d bytes, the test needs it to fail after %d", disk.buf.Len(), disk.limit)
		}
		if got := replay.requestCount(); got != 1 {
			t.Errorf("requests = %d, want 1 (write errors are not retried)", got)
		}
	})

	t.Run("short write without error", func(t *testing.T) {
		client, replay := newReplayClient(t, nil)
		dst := &shortWriter{}

		err := client.DownloadFile(context.Background(), 20, 470, 7850, dst)
		wantDestinationError(t, err, io.ErrShortWrite)
		if !dst.dropped {
			t.Fatal("the destination never dropped a write")
		}
		if got := replay.requestCount(); got != 1 {
			t.Errorf("requests = %d, want 1 (short writes are not retried)", got)
		}
	})
}

// --- bounds -----------------------------------------------------------------

// TestDownloadServerWithoutRangeSupport verifies that a server which answers
// every range request with the whole file does not have the destination reset
// and rewritten without end. Not captured: the live server serves ranges.
func TestDownloadServerWithoutRangeSupport(t *testing.T) {
	everyStream := map[int]int{0: 50000, 1: 50000, 2: 50000, 3: 50000, 4: 50000, 5: 50000}

	t.Run("a second whole file after a reset is rejected", func(t *testing.T) {
		client, replay := newReplayClient(t, &replayServer{ignoreRange: true, cuts: everyStream})
		dst := newHashingDestination()

		restarts := 0
		_, err := client.DownloadFileResumable(context.Background(), 20, 470, 7850, dst, &DownloadOptions{
			Restart: func() error {
				restarts++
				return dst.reset()
			},
		})
		_ = wantRejected(t, err, http.StatusOK, 50000)
		if restarts != 1 || replay.requestCount() != 3 {
			t.Errorf("restarts = %d, requests = %d, want 1 reset and 3 requests", restarts, replay.requestCount())
		}
		if dst.data.Len() != 50000 {
			t.Errorf("destination holds %d bytes, the error reports 50000", dst.data.Len())
		}
	})

	t.Run("a file is reset once as well", func(t *testing.T) {
		client, replay := newReplayClient(t, &replayServer{ignoreRange: true, cuts: everyStream})
		file, err := os.CreateTemp(t.TempDir(), "bdds-download-*.zip")
		if err != nil {
			t.Fatalf("CreateTemp: %v", err)
		}
		defer func() { _ = file.Close() }()

		err = client.DownloadFile(context.Background(), 20, 470, 7850, file)
		_ = wantRejected(t, err, http.StatusOK, 50000)
		if got := replay.requestCount(); got != 3 {
			t.Errorf("requests = %d, want 3", got)
		}
	})

	t.Run("rewriting a reset destination is not progress", func(t *testing.T) {
		client, replay := newReplayClient(t, &replayServer{ignoreRange: true, cuts: everyStream})
		client.config.MaxRetries = -1 // only streams that got somewhere are continued
		dst := newHashingDestination()

		_, err := client.DownloadFileResumable(context.Background(), 20, 470, 7850, dst, &DownloadOptions{Restart: dst.reset})
		interrupted := wantInterrupted(t, err)
		if interrupted.Offset != 50000 || dst.data.Len() != 50000 {
			t.Errorf("interrupted at %d with %d bytes", interrupted.Offset, dst.data.Len())
		}
		if got := replay.requestCount(); got != 2 {
			t.Errorf("requests = %d, want 2 (the stream after the reset was the last)", got)
		}
	})
}

// TestDownloadWaitsBeforeContinuing verifies that a broken stream is not
// continued without the retry delay, although it does not count as a retry.
func TestDownloadWaitsBeforeContinuing(t *testing.T) {
	client, replay := newReplayClient(t, &replayServer{cuts: map[int]int{0: 150000}})
	const delay = 300 * time.Millisecond
	client.config.RetryDelay = delay
	dst := newHashingDestination()

	start := time.Now()
	if _, err := client.DownloadFileResumable(context.Background(), 20, 470, 7850, dst, nil); err != nil {
		t.Fatalf("DownloadFileResumable: %v", err)
	}
	if elapsed := time.Since(start); elapsed < delay {
		t.Errorf("continued after %s, want a wait of %s", elapsed, delay)
	}
	dst.wantComplete(t, replay.content)
}

// TestDownloadReauthenticatesMoreThanOnce verifies that a long download may
// have its token rejected more than once, as long as a fresh token is not
// rejected right away. Not captured.
func TestDownloadReauthenticatesMoreThanOnce(t *testing.T) {
	unauthorized := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) }
	client, replay := newReplayClient(t, &replayServer{
		alter: map[int]http.HandlerFunc{0: unauthorized, 2: unauthorized},
		cuts:  map[int]int{1: 150000},
	})
	dst := newHashingDestination()

	if _, err := client.DownloadFileResumable(context.Background(), 20, 470, 7850, dst, nil); err != nil {
		t.Fatalf("DownloadFileResumable: %v", err)
	}
	dst.wantComplete(t, replay.content)
	if got := atomic.LoadInt32(replay.authCalls); got != 3 {
		t.Errorf("token requests = %d, want 3 (the first and one after each 401)", got)
	}
}

// TestDownloadRejectsNegativeOffset verifies that a negative offset is refused
// before any request.
func TestDownloadRejectsNegativeOffset(t *testing.T) {
	client, replay := newReplayClient(t, nil)
	_, err := client.DownloadFileResumable(context.Background(), 20, 470, 7850, newHashingDestination(), &DownloadOptions{Offset: -1})
	if err == nil || !strings.Contains(err.Error(), "invalid download offset -1") {
		t.Errorf("error = %v", err)
	}
	if got := replay.requestCount(); got != 0 {
		t.Errorf("requests = %d, want 0", got)
	}
}

// TestDownloadWholeFileAsRange verifies that a 206 which answers a request for
// the whole file with the whole file is accepted and is not counted as a
// continuation. Not captured: the live server answers such a request with 200.
func TestDownloadWholeFileAsRange(t *testing.T) {
	client, replay := newReplayClient(t, &replayServer{alter: map[int]http.HandlerFunc{
		0: func(w http.ResponseWriter, _ *http.Request) {
			header := http.Header{
				"Etag":           {capturedETag},
				"Content-Range":  {"bytes 0-406623/406624"},
				"Content-Length": {"406624"},
			}
			rawResponse(t, w, http.StatusPartialContent, header, recordedDownload(t))
		},
	}})
	dst := newHashingDestination()

	res, err := client.DownloadFileResumable(context.Background(), 20, 470, 7850, dst, nil)
	if err != nil {
		t.Fatalf("DownloadFileResumable: %v", err)
	}
	if res.Resumes != 0 || res.Size != capturedSize {
		t.Errorf("result = %+v, want the whole file and no resumes", *res)
	}
	dst.wantComplete(t, replay.content)
}
