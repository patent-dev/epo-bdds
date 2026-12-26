package bdds

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/patent-dev/epo-bdds/generated"
)

// DownloadOptions controls DownloadFileResumable. The zero value downloads the
// whole file from the start.
type DownloadOptions struct {
	// Offset continues an earlier, incomplete download: the destination must
	// already hold exactly the first Offset bytes of the file, and writes to
	// it must append after them. The request then asks only for the bytes
	// from Offset on. Anything derived from those first bytes (a running
	// hash, a byte counter) is the caller's to restore before the call.
	//
	// An Offset equal to the size of the file on the server is a complete
	// file: the call succeeds without writing (see DownloadFileResumable for
	// what is checked in that case).
	Offset int64

	// ETag is the entity tag of the file the first Offset bytes came from, as
	// reported by DownloadInterruptedError.ETag or DownloadResult.ETag. It is
	// sent as If-Range, so the server only continues when the file is still
	// the same one. Without it a download continued from Offset is not
	// protected against the file having been replaced in the meantime. It is
	// ignored when Offset is 0.
	ETag string

	// Progress, if set, is called after each write with the number of bytes
	// of the file the destination holds (Offset included) and the total file
	// size (-1 if unknown). The count starts over when the download restarts.
	Progress func(bytesWritten, totalBytes int64)

	// Restart, if set, is called when the server sent the whole file although
	// the destination already holds data (the range was ignored, or the file
	// changed and If-Range no longer matched). It must bring the destination
	// back to empty - truncate the file, reset any hash - so that the whole
	// file can be written from the start. It is called before any byte of the
	// new response is written. An error from it ends the download with a
	// *DestinationError.
	//
	// When Restart is nil, a destination that has both a Seek and a Truncate
	// method (as *os.File has) is rewound to its start and truncated; any
	// other destination makes the call fail with a *ResumeRejectedError, with
	// the destination left untouched.
	//
	// Once the destination was reset, what the caller passed as Offset no
	// longer describes it. If the call then fails, the error is a
	// *DownloadInterruptedError with the number of bytes it holds now, which
	// may be 0.
	Restart func() error

	// Stream, if set, is called for every response whose body is about to
	// be written to the destination: after its status and headers were
	// accepted, after the destination was reset if it had to be, and before
	// the first byte of that response is written. It tells where in the file
	// the stream starts and which file it belongs to, which is what a caller
	// needs to record, while the download runs, from where it could be
	// continued (DownloadOptions.Offset and ETag of a later call).
	//
	// It is called for the first response of the call, for every response
	// that continues a broken stream, and for the whole file that follows a
	// reset. It is not called for the request that only proves a complete
	// file unchanged, nor for a response that is rejected or fails before
	// its body is used.
	Stream func(DownloadStream)
}

// DownloadStream describes one response of a download whose body is about to
// be written to the destination.
type DownloadStream struct {
	// Offset is the position in the file of the first byte of the stream:
	// the number of bytes the destination holds at this point. It is 0 for
	// a download from the start and after a reset.
	Offset int64
	// Size is the total size of the file, -1 if the server did not say.
	Size int64
	// ETag is the entity tag of the file the stream belongs to if it is a
	// strong one, which is the only kind a later call can continue under
	// (If-Range); empty when the server sent none or a weak one. It is also
	// empty at an Offset above 0 unless every byte the destination holds
	// was written, or passed in DownloadOptions, under that same ETag: one
	// that only a later response brought says nothing about the bytes
	// before it.
	ETag string
}

// DownloadResult describes a completed download.
type DownloadResult struct {
	Size      int64  // bytes of the file the destination now holds, DownloadOptions.Offset included
	ETag      string // entity tag of the downloaded file, empty if the server sent none
	Resumes   int    // 206 responses whose body was appended to data the destination already held; the request that proves a complete file unchanged is not one
	Restarted bool   // the destination was reset and the whole file was written from the start
}

// DownloadFile downloads a file to the provided writer. It behaves like
// DownloadFileWithProgress without a progress callback.
func (c *Client) DownloadFile(ctx context.Context, productID, deliveryID, fileID int, dst io.Writer) error {
	return c.DownloadFileWithProgress(ctx, productID, deliveryID, fileID, dst, nil)
}

// DownloadFileWithProgress downloads a file to the provided writer with progress callback.
// It is DownloadFileResumable from offset 0 without a Restart callback; see
// there for the details. In short:
//
//   - A stream that breaks part-way is continued with a range request from
//     the last byte written. dst does not have to be seekable for that, and
//     progressFn continues from the bytes already written instead of starting
//     over.
//   - If the server sends the whole file again instead of the range, a dst
//     with Seek and Truncate methods (as *os.File has) is rewound, truncated
//     and written from the start, and progress starts over; any other dst
//     fails with a *ResumeRejectedError.
//   - A call that fails after writing to dst returns a
//     *DownloadInterruptedError that tells how many bytes dst holds, a failed
//     write to dst a *DestinationError. Both wrap the cause.
//   - progressFn is called after each write to dst with the bytes written so
//     far, and with a total of -1 when the server did not announce the size.
//   - Config.Timeout does not limit the transfer as a whole, only the wait
//     for the response and any gap without data.
//
// The output is always byte-exact or the call errors - never silently corrupted.
func (c *Client) DownloadFileWithProgress(ctx context.Context, productID, deliveryID, fileID int, dst io.Writer, progressFn func(bytesWritten, totalBytes int64)) error {
	_, err := c.DownloadFileResumable(ctx, productID, deliveryID, fileID, dst, &DownloadOptions{Progress: progressFn})
	return err
}

// DownloadFileResumable downloads a file to dst and can continue an incomplete
// download, both inside one call and across calls. opts may be nil.
//
// BDDS resets a download stream after 30 minutes. When a stream breaks after N
// bytes, the next attempt requests "Range: bytes=N-" and appends to dst, so
// dst (for example an io.MultiWriter of a file and a hash) sees every byte of
// the file exactly once and in order. A broken stream that delivered data
// does not count against Config.MaxRetries; Config.MaxResumes bounds how
// often that may happen in one call. Config.Timeout limits the wait for the
// response headers and any gap without data, not the transfer as a whole; a
// stream that stalls for that long is cut and continued like a broken one.
//
// The range request carries the ETag of the first response as If-Range: if
// the file was replaced on the server, the server sends the whole new file
// with status 200 instead of a range. That case, and a server that ignores
// the range, is never appended to dst: dst is reset first
// (DownloadOptions.Restart, or a rewind and truncation of a dst that supports
// both) or the call fails with a *ResumeRejectedError. A 206 response is only
// used when its Content-Range is exactly the requested range, its total size
// and ETag match what is known of the file, and it is not content-encoded.
//
// If-Range needs a strong ETag. BDDS sends one (storage path plus generation
// number) and no Last-Modified header, so the ETag is the only validator used.
// Should a response carry no strong ETag, the range request goes out without
// If-Range and the continuation is only checked against the total size and
// the ETag of the 206 response.
//
// When dst already holds as many bytes as the file has (a continued download
// whose stream failed after its last byte, or a DownloadOptions.Offset equal
// to the file size), the server answers the range request with 416 and the
// total size, without an ETag. With a strong ETag at hand the call then
// requests the last byte under If-Range, which proves that the file on the
// server is still the one dst was written from, and succeeds; if the file
// changed, it is downloaded anew as described above. Without a strong ETag
// the call succeeds on the size alone: nothing then shows that the file on
// the server is the one dst holds, only that it has the same length.
//
// A server that answers range requests with the whole file every time would
// have dst reset and rewritten over and over. One call resets dst once, which
// is what a replaced file needs; the next such answer fails with a
// *ResumeRejectedError instead.
//
// A response of unknown size (no Content-Length, which BDDS always sends) is
// complete when its body ends. On HTTP/1.1 without chunked encoding that end
// is the close of the connection, which a broken connection looks like too:
// only an announced size lets the library tell a truncated file from a
// complete one.
//
// A failed call reports what dst holds afterwards:
//
//   - *DownloadInterruptedError: exactly the first Offset bytes of the file;
//     continue with DownloadOptions.Offset and ETag from the error. This is
//     the error for every failure after dst was written to or reset.
//   - *ResumeRejectedError: bytes that cannot be continued; discard them.
//   - *DestinationError: a write to dst (including a short write) or its
//     reset failed, the content of dst is unknown. Not retried.
//   - any other error: what it held before the call.
//
// The output is byte-exact or the call errors.
func (c *Client) DownloadFileResumable(ctx context.Context, productID, deliveryID, fileID int, dst io.Writer, opts *DownloadOptions) (*DownloadResult, error) {
	d := &download{
		client:     c,
		productID:  productID,
		deliveryID: deliveryID,
		fileID:     fileID,
		dst:        dst,
		size:       -1,
	}
	if opts != nil {
		d.opts = *opts
	}
	if d.opts.Offset < 0 {
		return nil, fmt.Errorf("invalid download offset %d", d.opts.Offset)
	}
	if d.opts.Offset > 0 {
		d.have = d.opts.Offset
		d.etag = d.opts.ETag
		d.prefixETag = d.opts.ETag
	}

	started := time.Now()
	err := c.retry(ctx, func() error {
		err := d.attempt(ctx)
		if d.stalled {
			// The response body is closed by now. Drop the connection the
			// stalled stream ran on, unless other streams still use it, so
			// that the next attempt does not go out on a dead connection.
			d.stalled = false
			c.downloadHTTP.CloseIdleConnections()
		}
		return err
	}, func() bool { return d.progressed })
	if err == nil {
		return &DownloadResult{Size: d.have, ETag: d.etag, Resumes: d.resumes, Restarted: d.restarted}, nil
	}

	var rejected *ResumeRejectedError
	var failed *DestinationError
	if errors.As(err, &rejected) || errors.As(err, &failed) {
		return nil, err
	}
	// dst is not what it was before the call, but it is a clean prefix of
	// the file: tell the caller how long that prefix is now.
	if d.wrote || d.restarted {
		return nil, &DownloadInterruptedError{
			Offset:  d.have,
			Size:    d.size,
			ETag:    d.etag,
			Elapsed: time.Since(started),
			Err:     err,
		}
	}
	return nil, err
}

// download is the state of one DownloadFileResumable call across its attempts.
// It is the io.Writer the response bodies are copied to.
type download struct {
	client                        *Client
	productID, deliveryID, fileID int
	dst                           io.Writer
	opts                          DownloadOptions

	have       int64  // bytes of the file dst holds
	size       int64  // total file size, -1 until a response reports it
	etag       string // entity tag of the file dst holds a prefix of
	prefixETag string // entity tag every byte in dst was written or accepted under, "" if not known
	resumes    int
	restarts   int   // times this call reset dst
	wrote      bool  // this call wrote to dst
	restarted  bool  // this call reset dst
	progressed bool  // the current attempt added to what dst held, without resetting it
	resetNow   bool  // the current attempt reset dst
	stalled    bool  // the current attempt was cut by the stall timer
	writeErr   error // first failed write to dst
}

// maxDownloadRestarts is how often one call resets dst because the server
// sent the whole file instead of a range. A replaced file needs one reset; a
// second whole file means the server does not serve ranges.
const maxDownloadRestarts = 1

// Write appends to dst and keeps count. A short write without an error is a
// failed write: the bytes dst dropped cannot be delivered again.
func (d *download) Write(p []byte) (int, error) {
	n, err := d.dst.Write(p)
	if err == nil && n < len(p) {
		err = io.ErrShortWrite
	}
	if n > 0 {
		d.have += int64(n)
		d.wrote = true
		// Rewriting a reset dst is not progress: a server that ignores
		// Range would otherwise be retried without end.
		d.progressed = !d.resetNow
	}
	if err != nil {
		if d.writeErr == nil {
			d.writeErr = err
		}
		return n, err
	}
	if d.opts.Progress != nil {
		d.opts.Progress(d.have, d.size)
	}
	return n, nil
}

// errStalled is the cancellation cause of an attempt whose server stayed
// silent for Config.Timeout.
var errStalled = errors.New("download stalled")

// stallReader runs the stall timer of an attempt while a read from the
// response body is pending, so only time spent waiting for the server counts,
// not time dst takes to write.
type stallReader struct {
	r       io.Reader
	timer   *time.Timer
	timeout time.Duration
}

func (s *stallReader) Read(p []byte) (int, error) {
	s.timer.Reset(s.timeout)
	n, err := s.r.Read(p)
	s.timer.Stop()
	return n, err
}

// closeBody is deferred with the response it closes as argument, so that it
// never closes through a variable that was reassigned since.
func closeBody(resp *http.Response) {
	_ = resp.Body.Close()
}

// surplusWait bounds the single read that looks for bytes beyond the
// announced size when the response framing does not rule them out.
const surplusWait = time.Second

// attempt sends one request, for the whole file or for the missing rest, and
// copies the response body to dst.
func (d *download) attempt(ctx context.Context) error {
	d.progressed = false
	d.resetNow = false

	// The download HTTP client has no timeout of its own. Config.Timeout
	// bounds the wait for the response headers and for each read of the
	// body instead. The timer only runs while the server is waited for.
	timeout := d.client.config.Timeout
	attemptCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stallTimer := time.AfterFunc(timeout, func() { cancel(errStalled) })
	defer stallTimer.Stop()
	stalled := func(err error) error {
		if errors.Is(context.Cause(attemptCtx), errStalled) {
			d.stalled = true
			return fmt.Errorf("no data received for %s", timeout)
		}
		return err
	}

	ranged := d.have > 0
	resp, err := d.send(attemptCtx, d.have, ranged)
	stallTimer.Stop()
	if err != nil {
		return stalled(err)
	}
	defer closeBody(resp)

	// Captured: a range starting at the file size is answered with 416 and
	// "Content-Range: bytes */<size>", without an ETag.
	if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable && ranged {
		total, ok := parseUnsatisfiedRange(resp.Header.Get("Content-Range"))
		if ok && total == d.have {
			// dst holds as many bytes as the file has.
			d.size = total
			if !isStrongETag(d.etag) {
				return nil
			}
			// Ask for the last byte under If-Range: a 206 proves the
			// file is unchanged, a 200 carries the file that replaced it.
			stallTimer.Reset(timeout)
			proof, err := d.send(attemptCtx, d.have-1, true)
			stallTimer.Stop()
			if err != nil {
				return stalled(err)
			}
			defer closeBody(proof)
			if proof.StatusCode == http.StatusPartialContent {
				return d.checkRange(proof, d.have-1)
			}
			resp = proof
		}
	}

	switch resp.StatusCode {
	case http.StatusOK:
		// A redirect away from BDDS that ends in an HTML page (a login or
		// error page on another host) must not be saved as the file.
		if err := checkForeignHTML(d.client.apiHost, resp); err != nil {
			return err
		}
		if err := checkIdentityEncoding(resp); err != nil {
			return err
		}
		// The whole file is coming: it must not be appended to what dst
		// already holds.
		if d.have > 0 {
			if err := d.restart(resp); err != nil {
				return err
			}
		}
		d.size = resp.ContentLength
		d.etag = resp.Header.Get("ETag")
	case http.StatusPartialContent:
		if err := checkIdentityEncoding(resp); err != nil {
			return err
		}
		// Also refuses a range sent in answer to a request for the whole
		// file, unless it is the whole file.
		if err := d.checkRange(resp, d.have); err != nil {
			return err
		}
		if ranged {
			d.resumes++
		}
	case http.StatusRequestedRangeNotSatisfiable:
		total, ok := parseUnsatisfiedRange(resp.Header.Get("Content-Range"))
		if !ok {
			total = -1
		}
		return d.reject(resp, total, "the offset is not inside the file")
	case http.StatusNotFound:
		return &NotFoundError{
			Resource: "file",
			ID:       fmt.Sprintf("%d/%d/%d", d.productID, d.deliveryID, d.fileID),
		}
	default:
		body, _ := io.ReadAll(resp.Body)
		return statusToError(resp.StatusCode, resp.Header, body)
	}

	if d.have == 0 {
		d.prefixETag = d.etag
	}
	if d.opts.Stream != nil {
		stream := DownloadStream{Offset: d.have, Size: d.size}
		// An ETag that only a later response brought says nothing about
		// the bytes written before it.
		if isStrongETag(d.etag) && d.prefixETag == d.etag {
			stream.ETag = d.etag
		}
		d.opts.Stream(stream)
	}

	src := &stallReader{r: resp.Body, timer: stallTimer, timeout: timeout}
	var body io.Reader = src
	if d.size >= 0 {
		// Never write more than the announced size.
		body = io.LimitReader(src, d.size-d.have)
	}

	streamStart := time.Now()
	_, err = io.Copy(d, body)
	if d.writeErr != nil {
		return &nonRetryableError{err: &DestinationError{Err: fmt.Errorf("write failed at byte %d: %w", d.have, d.writeErr)}}
	}
	if d.size >= 0 && d.have == d.size {
		// Every announced byte is in dst. A stream that fails after its
		// last byte (as a reset HTTP/2 stream can) does not change that,
		// and one that stays open is not waited for. One that goes on
		// does: the announcement was wrong. A Content-Length rules that
		// out, the transport cuts the body there; without one (a range
		// in chunked encoding) a single read, waited for briefly, shows
		// whether more is coming.
		if err == nil && resp.ContentLength < 0 {
			src.timeout = min(timeout, surplusWait)
			if n, _ := src.Read(make([]byte, 1)); n > 0 {
				return d.reject(resp, d.size, "the server sent more bytes than it announced")
			}
		}
		return nil
	}
	if err == nil {
		if d.size < 0 {
			return nil
		}
		// The body ended cleanly before the announced size.
		err = io.ErrUnexpectedEOF
	}
	return fmt.Errorf("download stream ended at byte %d after %s: %w", d.have, time.Since(streamStart).Round(time.Millisecond), stalled(err))
}

// send requests the file, from byte start on when ranged. The body is always
// requested unencoded: byte offsets of a range refer to the stored file, and
// Go would otherwise ask for gzip on requests without a Range header.
func (d *download) send(ctx context.Context, start int64, ranged bool) (*http.Response, error) {
	params := &generated.DownloadFileParams{}
	if ranged {
		byteRange := "bytes=" + strconv.FormatInt(start, 10) + "-"
		params.Range = &byteRange
		if isStrongETag(d.etag) {
			params.IfRange = &d.etag
		}
	}
	identity := func(_ context.Context, req *http.Request) error {
		req.Header.Set("Accept-Encoding", "identity")
		return nil
	}
	return d.client.downloadClient.DownloadFile(ctx, d.productID, d.deliveryID, d.fileID, params, identity)
}

// checkIdentityEncoding fails a response whose body is not the plain file.
func checkIdentityEncoding(resp *http.Response) error {
	encoding := resp.Header.Get("Content-Encoding")
	if encoding == "" || strings.EqualFold(encoding, "identity") {
		return nil
	}
	return &nonRetryableError{err: fmt.Errorf("server sent the file with Content-Encoding %q although an unencoded body was requested", encoding)}
}

// Content-Range forms as captured from BDDS: "bytes 100-299/406624" on a 206
// and "bytes */406624" on a 416.
var (
	contentRangePattern     = regexp.MustCompile(`^bytes (\d+)-(\d+)/(\d+)$`)
	unsatisfiedRangePattern = regexp.MustCompile(`^bytes \*/(\d+)$`)
)

// parseUnsatisfiedRange returns the total size from the Content-Range of a
// 416 response.
func parseUnsatisfiedRange(contentRange string) (total int64, ok bool) {
	m := unsatisfiedRangePattern.FindStringSubmatch(contentRange)
	if m == nil {
		return 0, false
	}
	total, err := strconv.ParseInt(m[1], 10, 64)
	return total, err == nil
}

// checkRange verifies, before anything is written, that a 206 response
// carries the file dst holds a prefix of, from byte start to its end.
func (d *download) checkRange(resp *http.Response, start int64) error {
	contentRange := resp.Header.Get("Content-Range")
	m := contentRangePattern.FindStringSubmatch(contentRange)
	if m == nil {
		return d.reject(resp, -1, fmt.Sprintf("the server sent a range without a usable Content-Range header (%q)", contentRange))
	}
	var first, last, total int64
	for i, v := range []*int64{&first, &last, &total} {
		n, err := strconv.ParseInt(m[i+1], 10, 64)
		if err != nil {
			return d.reject(resp, -1, fmt.Sprintf("the server sent a range without a usable Content-Range header (%q)", contentRange))
		}
		*v = n
	}

	if first != start || last != total-1 {
		return d.reject(resp, total, fmt.Sprintf("the server sent the range %q instead of the bytes from %d to the end", contentRange, start))
	}
	if length := last - first + 1; resp.ContentLength >= 0 && resp.ContentLength != length {
		return d.reject(resp, total, fmt.Sprintf("the server announced %d bytes for the range %q", resp.ContentLength, contentRange))
	}
	if d.size >= 0 && total != d.size {
		return d.reject(resp, total, fmt.Sprintf("the file size changed from %d to %d bytes", d.size, total))
	}
	etag := resp.Header.Get("ETag")
	if d.etag != "" && etag != "" && etag != d.etag {
		return d.reject(resp, total, fmt.Sprintf("the file changed on the server (ETag %s, expected %s)", etag, d.etag))
	}

	d.size = total
	if d.etag == "" {
		d.etag = etag
	}
	return nil
}

// reject ends the download because resp cannot continue what dst holds.
// dst holds d.have bytes at that point, which the caller is told to discard.
func (d *download) reject(resp *http.Response, size int64, reason string) error {
	return &nonRetryableError{err: &ResumeRejectedError{
		Offset:     d.have,
		StatusCode: resp.StatusCode,
		Size:       size,
		ETag:       resp.Header.Get("ETag"),
		Reason:     reason,
	}}
}

// restart empties dst because resp carries the whole file although dst
// already holds data.
func (d *download) restart(resp *http.Response) error {
	if d.restarts == maxDownloadRestarts {
		return d.reject(resp, resp.ContentLength, fmt.Sprintf("the server sent the whole file instead of the requested range again, after the destination was already reset %d time(s)", d.restarts))
	}
	if d.opts.Restart != nil {
		if err := d.opts.Restart(); err != nil {
			return &nonRetryableError{err: &DestinationError{Err: fmt.Errorf("restart callback failed: %w", err)}}
		}
	} else {
		// Rewinding without truncating would leave the tail of the old
		// data behind a new file that is shorter.
		rewindable, ok := d.dst.(interface {
			io.Seeker
			Truncate(size int64) error
		})
		if !ok {
			reason := "the server sent the whole file instead of the requested range"
			if etag := resp.Header.Get("ETag"); d.etag != "" && etag != "" && etag != d.etag {
				reason = fmt.Sprintf("the file changed on the server (ETag %s, expected %s), so it sent the whole file", etag, d.etag)
			}
			return d.reject(resp, resp.ContentLength, reason+", and the destination cannot be rewound and truncated")
		}
		if _, err := rewindable.Seek(0, io.SeekStart); err != nil {
			return &nonRetryableError{err: &DestinationError{Err: fmt.Errorf("rewinding for a download restart failed: %w", err)}}
		}
		if err := rewindable.Truncate(0); err != nil {
			return &nonRetryableError{err: &DestinationError{Err: fmt.Errorf("truncating for a download restart failed: %w", err)}}
		}
	}
	d.have = 0
	d.restarts++
	d.restarted = true
	d.resetNow = true
	return nil
}

// isStrongETag reports whether etag may be used in If-Range, which requires a
// strong validator: a quoted tag without the weak prefix W/.
func isStrongETag(etag string) bool {
	return strings.HasPrefix(etag, `"`)
}
