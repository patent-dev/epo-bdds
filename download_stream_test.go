package bdds

import (
	"context"
	"net/http"
	"slices"
	"strconv"
	"testing"
)

// streamRecorder collects the DownloadOptions.Stream calls of a download and
// checks at each call that nothing of that stream was written yet: the
// destination holds exactly the bytes before the stream's offset.
type streamRecorder struct {
	t       *testing.T
	dst     *hashingDestination
	streams []DownloadStream
}

func (r *streamRecorder) record(s DownloadStream) {
	if got := int64(r.dst.data.Len()); got != s.Offset {
		r.t.Errorf("stream at offset %d announced while the destination holds %d bytes", s.Offset, got)
	}
	r.streams = append(r.streams, s)
}

func (r *streamRecorder) want(streams ...DownloadStream) {
	r.t.Helper()
	if !slices.Equal(r.streams, streams) {
		r.t.Errorf("streams = %+v, want %+v", r.streams, streams)
	}
}

// TestDownloadStreamCallback replays the captured exchanges; the broken
// streams are not captured (see replayServer).
func TestDownloadStreamCallback(t *testing.T) {
	at := func(offset int64) DownloadStream {
		return DownloadStream{Offset: offset, Size: capturedSize, ETag: capturedETag}
	}

	t.Run("a fresh download is one stream from the start", func(t *testing.T) {
		client, replay := newReplayClient(t, nil)
		dst := newHashingDestination()
		rec := &streamRecorder{t: t, dst: dst}
		if _, err := client.DownloadFileResumable(context.Background(), 20, 470, 7850, dst, &DownloadOptions{Stream: rec.record}); err != nil {
			t.Fatalf("DownloadFileResumable: %v", err)
		}
		rec.want(at(0))
		dst.wantComplete(t, replay.content)
	})

	t.Run("every stream that continues a broken one", func(t *testing.T) {
		eachProtocol(t, func(t *testing.T, h2 bool) {
			client, replay := newReplayClient(t, &replayServer{h2: h2, cuts: map[int]int{0: 150000, 1: 100000}})
			dst := newHashingDestination()
			rec := &streamRecorder{t: t, dst: dst}
			res, err := client.DownloadFileResumable(context.Background(), 20, 470, 7850, dst, &DownloadOptions{Stream: rec.record})
			if err != nil {
				t.Fatalf("DownloadFileResumable: %v", err)
			}
			rec.want(at(0), at(150000), at(250000))
			if res.Resumes != 2 {
				t.Errorf("resumes = %d, want 2", res.Resumes)
			}
			dst.wantComplete(t, replay.content)
		})
	})

	t.Run("a call that continues an earlier one", func(t *testing.T) {
		client, replay := newReplayClient(t, nil)
		dst := prefilledDestination(t, replay.content, 406000)
		rec := &streamRecorder{t: t, dst: dst}
		_, err := client.DownloadFileResumable(context.Background(), 20, 470, 7850, dst,
			&DownloadOptions{Offset: 406000, ETag: capturedETag, Stream: rec.record})
		if err != nil {
			t.Fatalf("DownloadFileResumable: %v", err)
		}
		rec.want(at(406000))
		dst.wantComplete(t, replay.content)
	})

	t.Run("the whole file after a reset, once the destination is empty", func(t *testing.T) {
		client, replay := newReplayClient(t, nil)
		dst := prefilledDestination(t, replay.content, 406000)
		rec := &streamRecorder{t: t, dst: dst}
		var order []string
		res, err := client.DownloadFileResumable(context.Background(), 20, 470, 7850, dst, &DownloadOptions{
			Offset: 406000,
			ETag:   capturedStaleETag,
			Restart: func() error {
				order = append(order, "restart")
				return dst.reset()
			},
			Stream: func(s DownloadStream) {
				order = append(order, "stream")
				rec.record(s)
			},
		})
		if err != nil {
			t.Fatalf("DownloadFileResumable: %v", err)
		}
		// The stream is the file the server has now, not the one named in
		// the options.
		rec.want(at(0))
		if !slices.Equal(order, []string{"restart", "stream"}) || !res.Restarted {
			t.Errorf("order = %v, restarted = %v; want the reset before the stream is announced", order, res.Restarted)
		}
		dst.wantComplete(t, replay.content)
	})

	t.Run("a rejected response is no stream", func(t *testing.T) {
		client, replay := newReplayClient(t, nil)
		dst := prefilledDestination(t, replay.content, 406000)
		rec := &streamRecorder{t: t, dst: dst}
		_, err := client.DownloadFileResumable(context.Background(), 20, 470, 7850, dst,
			&DownloadOptions{Offset: 406000, ETag: capturedStaleETag, Stream: rec.record})
		_ = wantRejected(t, err, 200, 406000)
		rec.want()
	})

	t.Run("the request that proves a complete file unchanged is no stream", func(t *testing.T) {
		client, replay := newReplayClient(t, nil)
		dst := prefilledDestination(t, replay.content, capturedSize)
		rec := &streamRecorder{t: t, dst: dst}
		_, err := client.DownloadFileResumable(context.Background(), 20, 470, 7850, dst,
			&DownloadOptions{Offset: capturedSize, ETag: capturedETag, Stream: rec.record})
		if err != nil {
			t.Fatalf("DownloadFileResumable: %v", err)
		}
		if got := replay.requestCount(); got != 2 {
			t.Fatalf("requests = %d, want the range and its proof", got)
		}
		rec.want()
	})

	t.Run("a complete file that was replaced is a stream from the start", func(t *testing.T) {
		client, replay := newReplayClient(t, nil)
		dst := prefilledDestination(t, replay.content, capturedSize)
		rec := &streamRecorder{t: t, dst: dst}
		_, err := client.DownloadFileResumable(context.Background(), 20, 470, 7850, dst,
			&DownloadOptions{Offset: capturedSize, ETag: capturedStaleETag, Restart: dst.reset, Stream: rec.record})
		if err != nil {
			t.Fatalf("DownloadFileResumable: %v", err)
		}
		rec.want(at(0))
		dst.wantComplete(t, replay.content)
	})

	// A weak ETag cannot guard a later range request, so it is not reported.
	for name, replay := range map[string]*replayServer{
		"a weak ETag is reported as none": {etag: "W/" + capturedETag},
		"no ETag":                         {noETag: true},
	} {
		t.Run(name, func(t *testing.T) {
			replay.cuts = map[int]int{0: 150000}
			client, replay := newReplayClient(t, replay)
			dst := newHashingDestination()
			rec := &streamRecorder{t: t, dst: dst}
			if _, err := client.DownloadFileResumable(context.Background(), 20, 470, 7850, dst, &DownloadOptions{Stream: rec.record}); err != nil {
				t.Fatalf("DownloadFileResumable: %v", err)
			}
			rec.want(DownloadStream{Offset: 0, Size: capturedSize}, DownloadStream{Offset: 150000, Size: capturedSize})
			dst.wantComplete(t, replay.content)
		})
	}

	// An ETag that only a later response brings does not cover the bytes
	// written before it: they may be from a file that was replaced since.
	t.Run("an ETag that appears on a continuing stream is not reported", func(t *testing.T) {
		replay := &replayServer{cuts: map[int]int{1: 100000}}
		replay.alter = map[int]http.HandlerFunc{0: func(w http.ResponseWriter, _ *http.Request) {
			header := http.Header{}
			header.Set("Content-Type", "application/octet-stream")
			header.Set("Content-Length", strconv.Itoa(capturedSize))
			rawResponse(t, w, http.StatusOK, header, replay.content[:150000])
		}}
		client, replay := newReplayClient(t, replay)
		dst := newHashingDestination()
		rec := &streamRecorder{t: t, dst: dst}
		res, err := client.DownloadFileResumable(context.Background(), 20, 470, 7850, dst, &DownloadOptions{Stream: rec.record})
		if err != nil {
			t.Fatalf("DownloadFileResumable: %v", err)
		}
		rec.want(DownloadStream{Offset: 0, Size: capturedSize}, DownloadStream{Offset: 150000, Size: capturedSize},
			DownloadStream{Offset: 250000, Size: capturedSize})
		// What the call accepts and returns is unchanged.
		if res.ETag != capturedETag || res.Resumes != 2 {
			t.Errorf("result = %+v, want the ETag of the continuing streams and 2 resumes", res)
		}
		dst.wantComplete(t, replay.content)
	})

	t.Run("stored bytes passed in without an ETag are not covered by a later one", func(t *testing.T) {
		client, replay := newReplayClient(t, nil)
		dst := prefilledDestination(t, replay.content, 406000)
		rec := &streamRecorder{t: t, dst: dst}
		_, err := client.DownloadFileResumable(context.Background(), 20, 470, 7850, dst,
			&DownloadOptions{Offset: 406000, Stream: rec.record})
		if err != nil {
			t.Fatalf("DownloadFileResumable: %v", err)
		}
		rec.want(DownloadStream{Offset: 406000, Size: capturedSize})
		dst.wantComplete(t, replay.content)
	})
}
