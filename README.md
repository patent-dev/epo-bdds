# EPO BDDS Go Client

[![CI](https://github.com/patent-dev/epo-bdds/actions/workflows/ci.yml/badge.svg)](https://github.com/patent-dev/epo-bdds/actions/workflows/ci.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/patent-dev/epo-bdds.svg)](https://pkg.go.dev/github.com/patent-dev/epo-bdds)
[![Go Report Card](https://goreportcard.com/badge/github.com/patent-dev/epo-bdds)](https://goreportcard.com/report/github.com/patent-dev/epo-bdds)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

A Go client for the European Patent Office's Bulk Data Distribution Service
(BDDS) REST API - product discovery, delivery listing, and downloading of bulk
datasets such as DOCDB, INPADOC, and EP full-text.

## Overview

- **Product discovery** - list products, fetch a product with its deliveries,
  look up a product by name, get the latest delivery.
- **File downloads** - stream a delivery file to any `io.Writer`, with an
  optional progress callback for large files. Interrupted streams are
  continued with HTTP range requests instead of starting over.
- **Automatic auth** - OAuth2 password grant; tokens are cached and refreshed
  before expiry. Every endpoint requires an EPO account.
- **Robust requests** - retry with backoff and automatic re-authentication on
  expiry; typed errors for the common failure cases.

## Installation

```bash
go get github.com/patent-dev/epo-bdds
```

## Getting access

Every BDDS request needs an EPO account, including the product list and free
products; paid products also need a subscription to the product. The client
authenticates via OAuth2 password grant. Without credentials, requests fail with
an `*AuthError` (BDDS redirects them to the interactive EPO login).

1. Open the [BDDS portal](https://publication-bdds.apps.epo.org) to browse the
   product catalogue, then start sign-in / registration.

2. Sign in with your EPO account, or create one at the
   [EPO login](https://login.epo.org).

3. Subscribe to the products you need (free products need no subscription, but
   still need the account).

4. Export your EPO credentials for the client and demo:
   ```bash
   export EPO_BDDS_USERNAME=...
   export EPO_BDDS_PASSWORD=...
   ```


## Quick start

```go
package main

import (
    "context"
    "fmt"
    "log"
    "os"

    bdds "github.com/patent-dev/epo-bdds"
)

func main() {
    // Every BDDS endpoint requires an EPO account.
    client, err := bdds.NewClient(&bdds.Config{
        Username: os.Getenv("EPO_BDDS_USERNAME"),
        Password: os.Getenv("EPO_BDDS_PASSWORD"),
    })
    if err != nil {
        log.Fatal(err)
    }

    products, err := client.ListProducts(context.Background())
    if err != nil {
        log.Fatal(err)
    }

    fmt.Printf("Found %d products\n", len(products))
    for _, p := range products {
        fmt.Printf("- [%d] %s\n", p.ID, p.Name)
    }
}
```

## Usage

### Configuration

```go
config := &bdds.Config{
    Username:   "your-username",                          // required: EPO account
    Password:   "your-password",                          // required
    BaseURL:    "https://publication-bdds.apps.epo.org",  // default
    UserAgent:  "YourApp/1.0",                            // optional
    MaxRetries: 3,                                        // default: 3, negative: no retries
    RetryDelay: time.Second,                              // delay between retries, default: 1s
    Timeout:    30 * time.Second,                         // per request incl. body, default: 30s
    MaxResumes: 100,                                      // continuations of one download, default: 100
}

client, err := bdds.NewClient(config)
```

`RetryDelay` and `Timeout` are `time.Duration` values. For file downloads
`Timeout` is not a limit on the whole transfer, see
[Interrupted and resumed downloads](#interrupted-and-resumed-downloads).

### Product discovery

```go
// List all available products.
products, err := client.ListProducts(ctx)

// Get a product with its deliveries.
product, err := client.GetProduct(ctx, 3) // EP DocDB front file

// Find a product by name.
product, err := client.GetProductByName(ctx, "EP DocDB front file")

// Get the most recent delivery for a product.
delivery, err := client.GetLatestDelivery(ctx, 3)
```

`GetProduct` returns a `*ProductWithDeliveries`; each delivery lists its files:

```go
for _, d := range product.Deliveries {
    fmt.Printf("%s - %d files\n", d.DeliveryName, len(d.Files))
}
```

### File downloads

With the product, delivery, and file IDs, a file streams to any `io.Writer`:

```go
f, err := os.Create("download.zip")
if err != nil {
    log.Fatal(err)
}
defer f.Close()

err = client.DownloadFile(ctx, productID, deliveryID, fileID, f)
```

Use `DownloadFileWithProgress` for a progress callback on large files:

```go
err = client.DownloadFileWithProgress(ctx, 3, 12345, 67890, f,
    func(bytesWritten, totalBytes int64) {
        fmt.Printf("\rProgress: %.1f%%", float64(bytesWritten)*100/float64(totalBytes))
    })
```

### Interrupted and resumed downloads

BDDS resets a download stream after 30 minutes, so a large file on a slow
connection never arrives in one stream. All download methods therefore continue
a broken stream with `Range: bytes=N-` from the last byte written. The
destination only ever gets appended to, so it does not have to be seekable and
may hash while writing.

- A broken stream that delivered data does not count against `MaxRetries`;
  `MaxResumes` bounds how often one call continues that way. `MaxRetries` bounds
  consecutive attempts that delivered nothing.
- `Timeout` does not limit a download as a whole. It limits the wait for the
  response headers and any gap without data; a stream that stalls for that long
  is cut and continued like a broken one.

The range request carries the `ETag` of the first response as `If-Range`. If the
file was replaced on the server in the meantime, the server sends the whole new
file instead of a range. The library never appends that to partial output: it
resets the destination first, or fails with a `*ResumeRejectedError` when it
cannot. A range answer is only used when it is exactly the requested
continuation of the same file (range, total size, `ETag`, no content encoding).

`DownloadFileResumable` exposes this, and continues a download across calls:

```go
hasher := sha1.New()
dst := io.MultiWriter(f, hasher)

opts := &bdds.DownloadOptions{
    // Called when the server sends the whole file although dst holds data.
    Restart: func() error {
        hasher.Reset()
        if err := f.Truncate(0); err != nil {
            return err
        }
        _, err := f.Seek(0, io.SeekStart)
        return err
    },
}

// One call already continues broken streams by itself. Calling again is for
// the case that it gave up; bound it and wait in between.
const rounds = 5
for round := 1; ; round++ {
    res, err := client.DownloadFileResumable(ctx, productID, deliveryID, fileID, dst, opts)
    if err == nil {
        fmt.Printf("%d bytes, %d resumes\n", res.Size, res.Resumes)
        break
    }
    // dst holds exactly the first Offset bytes of the file (possibly none,
    // if it was reset): continue from there. Any other error is final.
    var interrupted *bdds.DownloadInterruptedError
    if !errors.As(err, &interrupted) || round == rounds {
        log.Fatal(err)
    }
    opts.Offset, opts.ETag = interrupted.Offset, interrupted.ETag

    select {
    case <-ctx.Done():
        log.Fatal(ctx.Err())
    case <-time.After(time.Duration(round) * time.Minute):
    }
}
```

- `Offset` tells the library that the destination already holds exactly the
  first `Offset` bytes; only the rest is requested. Restoring anything derived
  from those bytes (a hash over a partial file found on disk) is up to you.
- `ETag` guards the continuation. Without it, a download continued from
  `Offset` is not protected against a file replaced in the meantime.
- An `Offset` equal to the file size is a complete file and succeeds without
  writing. With a strong `ETag` this is proven by requesting the last byte
  under `If-Range`; without one only the size is known to match.
- Without `Restart`, a destination with `Seek` and `Truncate` methods (such as
  `*os.File`) is rewound and truncated; any other destination makes the call
  fail with a `*ResumeRejectedError` and is left untouched.
- `Stream`, if set, is called for every response whose body is about to be
  written, before its first byte: with the offset in the file the stream
  starts at (0 for a fresh download and after a reset), the total size, and
  the ETag if it is a strong one and every byte the destination holds was
  written or passed in under it (empty otherwise, so also when an earlier
  response of the call had no ETag and a later one has). It fires for the first
  response, for each stream that continues a broken one and for the whole
  file after a reset, not for the request that proves a complete file
  unchanged. With it a caller can record while the download runs from where
  it could be continued, instead of learning the ETag only when the call
  ends:

  ```go
  opts.Stream = func(s bdds.DownloadStream) {
      // The destination holds s.Offset bytes of the file s.ETag names.
      saveResumePoint(s.Offset, s.ETag)
  }
  ```
- One call resets the destination once. If the server then sends the whole
  file instead of a range again, it does not serve ranges and the call fails
  with a `*ResumeRejectedError`.
- Without a `Content-Length` (BDDS always sends one) a truncated file cannot
  always be told from a complete one.

A failed download tells what the destination holds afterwards:

| Error | Destination holds | What to do |
|-------|-------------------|------------|
| `*DownloadInterruptedError` | exactly the first `Offset` bytes of the file (0 after a reset) | continue with `Offset` and `ETag` from the error |
| `*ResumeRejectedError` | `Offset` bytes that cannot be continued | discard them, download from 0 |
| `*DestinationError` | unknown: a write or the reset failed (never retried) | fix the destination, discard, download from 0 |
| any other error | what it held before the call | the offset you passed still applies |

### Common product IDs

| ID | Name | Description |
|----|------|-------------|
| 3  | EP DocDB front file | Bibliographic data (front file) |
| 4  | EP full-text data - front file | Full-text patent data |
| 14 | EP DocDB back file | Bibliographic data (back file) |
| 17 | PATSTAT Global | Patent statistics database |
| 18 | PATSTAT EP Register | EP register data |

### Demo

An interactive demo exercises every method. Set credentials and run it:

```bash
export EPO_BDDS_USERNAME=your-username
export EPO_BDDS_PASSWORD=your-password
cd demo && go run demo.go
```

See [demo/README.md](demo/README.md) for details.

## Error handling

The library returns typed errors you can match with `errors.As`:

```go
var authErr *bdds.AuthError
if errors.As(err, &authErr) {
    fmt.Printf("auth failed (status %d): %s\n", authErr.StatusCode, authErr.Message)
}

var notFound *bdds.NotFoundError
if errors.As(err, &notFound) {
    fmt.Printf("%s not found: %s\n", notFound.Resource, notFound.ID)
}

var rateLimit *bdds.RateLimitError
if errors.As(err, &rateLimit) {
    fmt.Printf("rate limited, retry after %d seconds\n", rateLimit.RetryAfter)
}

// A download failed after it changed the destination, which now holds
// exactly the first Offset bytes and can be continued (see above).
var interrupted *bdds.DownloadInterruptedError
if errors.As(err, &interrupted) {
    fmt.Printf("stopped at byte %d of %d after %s\n", interrupted.Offset, interrupted.Size, interrupted.Elapsed)
}

// A download could not be continued from its offset (the file changed or the
// range was not served) and the destination could not be reset: discard the
// partial data and download from the start.
var rejected *bdds.ResumeRejectedError
if errors.As(err, &rejected) {
    fmt.Printf("cannot resume at byte %d (status %d): %s\n", rejected.Offset, rejected.StatusCode, rejected.Reason)
}

// Writing to the download destination, or resetting it, failed. What it
// holds is unknown.
var destination *bdds.DestinationError
if errors.As(err, &destination) {
    fmt.Printf("destination failed: %v\n", destination.Err)
}
```

## Testing

```bash
make test              # unit tests (mock HTTP server, race)
make test-integration  # integration tests against the real API, needs credentials
make lint
```

Integration tests require valid EPO BDDS credentials and skip gracefully when
they are not set or a product is not accessible for your account:

```bash
export EPO_BDDS_USERNAME=your-username
export EPO_BDDS_PASSWORD=your-password
```

## Regenerating from OpenAPI

The typed code under `generated/` is produced from the hand-crafted `openapi.yaml`
with [oapi-codegen](https://github.com/oapi-codegen/oapi-codegen), pinned to
v2.5.0 in the `//go:generate` directives in `client.go` (other versions emit
different code). If you change the spec, regenerate it; the generator is
fetched and run with `go run`, nothing has to be installed:

```bash
make generate
```

The functions in `generated/` follow the spec one to one. The download
operation there (`DownloadFile`, `NewDownloadFileRequest`,
`DownloadFileWithResponse`) takes a `*DownloadFileParams` argument for the
`Range` and `If-Range` request headers; pass `nil` for a plain download.

## Related projects

Part of the [patent.dev](https://patent.dev) open-source patent data ecosystem:

- [epo-ops](https://github.com/patent-dev/epo-ops) - EPO Open Patent Services client (bibliographic, full text, families, legal status, images)
- [uspto-odp](https://github.com/patent-dev/uspto-odp) - USPTO Open Data Portal client (patents, PTAB, TSDR, full text)
- [dpma-connect-plus](https://github.com/patent-dev/dpma-connect-plus) - DPMA Connect Plus client (patents, designs, trademarks)

The [bulk-file-loader](https://github.com/patent-dev/bulk-file-loader) uses these libraries for automated patent data downloads.

## License

MIT - Funktionslust GmbH / patent.dev.
