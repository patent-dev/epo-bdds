package bdds

import (
	"fmt"
	"time"
)

// AuthError represents an authentication error
type AuthError struct {
	StatusCode int
	Message    string
}

func (e *AuthError) Error() string {
	return fmt.Sprintf("authentication failed (status %d): %s", e.StatusCode, e.Message)
}

// NotFoundError represents a resource not found error
type NotFoundError struct {
	Resource string
	ID       string
}

func (e *NotFoundError) Error() string {
	return fmt.Sprintf("%s not found: %s", e.Resource, e.ID)
}

// RateLimitError represents a rate limit error
type RateLimitError struct {
	RetryAfter int // seconds
}

func (e *RateLimitError) Error() string {
	return fmt.Sprintf("rate limited, retry after %d seconds", e.RetryAfter)
}

// A failed download reports what the destination holds afterwards:
//
//   - *DownloadInterruptedError: exactly the first Offset bytes of the file.
//     The download can be continued from there.
//   - *ResumeRejectedError: Offset bytes that cannot be continued. Discard
//     them and download from offset 0.
//   - *DestinationError: unknown, a write to the destination or its reset
//     failed part-way.
//   - any other error: what it held before the call. The call wrote nothing
//     and did not reset it.

// DownloadInterruptedError reports a download that changed the destination and
// then failed without completing: the retry policy was used up, the context
// ended, or a request failed permanently. The destination holds exactly the
// first Offset bytes of the file, so the download can be continued by calling
// DownloadFileResumable with DownloadOptions.Offset = Offset and
// DownloadOptions.ETag = ETag.
//
// Offset is 0 when the destination was reset during the call (see
// DownloadOptions.Restart) and nothing was written afterwards; whatever the
// caller passed as DownloadOptions.Offset no longer applies. The cause stays
// reachable via errors.Is/As.
type DownloadInterruptedError struct {
	Offset  int64         // bytes of the file the destination holds: the offset to resume from
	Size    int64         // total file size reported by the server, -1 if unknown
	ETag    string        // entity tag of the file the Offset bytes belong to, empty if the server sent none
	Elapsed time.Duration // duration of the whole call, including retries
	Err     error         // the failure that ended the last attempt
}

func (e *DownloadInterruptedError) Error() string {
	return fmt.Sprintf("download interrupted at byte %d of %d after %s: %v", e.Offset, e.Size, e.Elapsed.Round(time.Millisecond), e.Err)
}

func (e *DownloadInterruptedError) Unwrap() error {
	return e.Err
}

// ResumeRejectedError reports that a download could not be continued from the
// bytes the destination holds and that the destination could not be reset by
// the library. The destination holds Offset bytes, which are not usable: the
// caller must discard them (truncate the file, reset any hash) and download
// from offset 0.
//
// The response that led to the rejection was refused before any of it was
// written, with one exception: when a server sends more bytes than it
// announced, the announced part is already written and counted in Offset.
type ResumeRejectedError struct {
	Offset     int64  // bytes the destination holds: the offset the download tried to continue from
	StatusCode int    // 200: whole file sent instead of the range; 206: range does not match the request; 416: offset is not inside the file
	Size       int64  // total file size reported by the rejecting response, -1 if unknown
	ETag       string // entity tag of the file now on the server, empty if the response carried none
	Reason     string
}

func (e *ResumeRejectedError) Error() string {
	return fmt.Sprintf("cannot resume download at byte %d (status %d): %s", e.Offset, e.StatusCode, e.Reason)
}

// DestinationError reports that writing to the download destination, or
// resetting it for a restart, failed. The content of the destination is
// unknown: it is neither complete nor a prefix that can be continued. Such a
// failure is never retried. The cause stays reachable via errors.Is/As.
type DestinationError struct {
	Err error
}

func (e *DestinationError) Error() string {
	return fmt.Sprintf("download destination failed: %v", e.Err)
}

func (e *DestinationError) Unwrap() error {
	return e.Err
}

// statusError represents an unexpected HTTP status response. It carries the
// status code so retry logic can distinguish transient (5xx) from permanent
// (4xx) failures.
type statusError struct {
	StatusCode int
	Body       string
}

func (e *statusError) Error() string {
	return fmt.Sprintf("unexpected status %d: %s", e.StatusCode, e.Body)
}

// nonRetryableError marks a permanent failure so the retry loop stops
// immediately instead of exhausting attempts. It wraps the underlying error,
// which stays reachable via errors.Is/As.
type nonRetryableError struct {
	err error
}

func (e *nonRetryableError) Error() string {
	return e.err.Error()
}

func (e *nonRetryableError) Unwrap() error {
	return e.err
}
