// Package bdds provides a Go client for the European Patent Office's Bulk Data
// Distribution Service (BDDS), covering product discovery, delivery listing, and
// downloading of bulk patent datasets such as DOCDB, INPADOC, and EP full-text.
package bdds

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/patent-dev/epo-bdds/generated"
)

// The typed client under generated/ is produced from openapi.yaml. The
// generator version is pinned: other versions emit different code.
//
//go:generate go run github.com/oapi-codegen/oapi-codegen/v2/cmd/oapi-codegen@v2.5.0 -package generated -generate client -o generated/client_gen.go openapi.yaml
//go:generate go run github.com/oapi-codegen/oapi-codegen/v2/cmd/oapi-codegen@v2.5.0 -package generated -generate types -o generated/types_gen.go openapi.yaml

// Version is the library version. It surfaces through the default User-Agent.
const Version = "0.2.5"

// DefaultUserAgent identifies this library in outbound requests.
const DefaultUserAgent = "epo-bdds-go/" + Version + " (patent.dev; +https://github.com/patent-dev/epo-bdds)"

const (
	// Default OAuth2 token TTL, used when the token response omits expires_in.
	defaultTokenTTL = time.Hour
	// Refresh token 5 minutes before expiry for safety
	tokenRefreshBuffer = 5 * time.Minute
)

// Client is the main EPO BDDS API client
type Client struct {
	config          *Config
	apiHost         string // host of BaseURL
	httpClient      *http.Client
	generatedClient *generated.ClientWithResponses

	// File downloads use their own HTTP client: http.Client.Timeout covers
	// the whole response body, which would cut every large download, so this
	// one has none and each download attempt watches for a stalled stream
	// instead (see download.attempt).
	downloadHTTP   *http.Client
	downloadClient *generated.Client

	tokenMu     sync.Mutex
	token       string
	tokenExpiry time.Time
}

// Config holds client configuration
type Config struct {
	Username   string        // EPO BDDS username
	Password   string        // EPO BDDS password
	BaseURL    string        // Base URL for API (default: https://publication-bdds.apps.epo.org)
	UserAgent  string        // Optional custom user agent
	MaxRetries int           // Maximum number of retries (default: 3; negative: no retries)
	RetryDelay time.Duration // Delay between retries (default: 1s)

	// Timeout limits a whole request including its response body (default:
	// 30s). File downloads are the exception: there it limits the wait for
	// the response headers and any gap without data, not the transfer as a
	// whole, so a large file is not cut while data keeps arriving.
	Timeout time.Duration

	// MaxResumes is how often one download may be continued after a stream
	// broke that had delivered data. Such a break does not count against
	// MaxRetries, which then only bounds consecutive attempts without any
	// data (default: 100; negative: every broken stream counts against
	// MaxRetries).
	MaxResumes int
}

// DefaultConfig returns default configuration
func DefaultConfig() *Config {
	return &Config{
		BaseURL:    "https://publication-bdds.apps.epo.org",
		UserAgent:  DefaultUserAgent,
		MaxRetries: 3,
		RetryDelay: time.Second,
		Timeout:    30 * time.Second,
		MaxResumes: 100,
	}
}

// NewClient creates a new EPO BDDS API client.
// Every BDDS endpoint requires an EPO account, including the product list and
// free products; without credentials requests fail with an *AuthError.
func NewClient(config *Config) (*Client, error) {
	// Copy the caller's config so applying defaults never mutates their struct.
	cfg := DefaultConfig()
	if config != nil {
		*cfg = *config
	}

	// Apply defaults for any unset fields.
	defaults := DefaultConfig()
	if cfg.BaseURL == "" {
		cfg.BaseURL = defaults.BaseURL
	}
	if cfg.UserAgent == "" {
		cfg.UserAgent = defaults.UserAgent
	}
	if cfg.MaxRetries == 0 {
		cfg.MaxRetries = defaults.MaxRetries
	}
	if cfg.RetryDelay == 0 {
		cfg.RetryDelay = defaults.RetryDelay
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = defaults.Timeout
	}
	if cfg.MaxResumes == 0 {
		cfg.MaxResumes = defaults.MaxResumes
	}
	config = cfg

	httpClient := &http.Client{
		Timeout:       config.Timeout,
		CheckRedirect: refuseLoginRedirect,
	}

	base, err := url.Parse(config.BaseURL)
	if err != nil {
		return nil, fmt.Errorf("invalid base URL: %w", err)
	}

	client := &Client{
		config:     config,
		apiHost:    base.Host,
		httpClient: httpClient,
	}

	// Create generated client with request editor that adds auth
	genClient, err := generated.NewClientWithResponses(
		config.BaseURL+"/bdds/bdds-bff-service/prod/api",
		generated.WithHTTPClient(httpClient),
		generated.WithRequestEditorFn(client.authRequestEditor),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create client: %w", err)
	}
	client.generatedClient = genClient

	client.downloadHTTP = &http.Client{CheckRedirect: refuseLoginRedirect}
	client.downloadClient, err = generated.NewClient(
		config.BaseURL+"/bdds/bdds-bff-service/prod/api",
		generated.WithHTTPClient(client.downloadHTTP),
		generated.WithRequestEditorFn(client.authRequestEditor),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create download client: %w", err)
	}

	return client, nil
}

// loginHost is where BDDS sends unauthenticated requests.
const loginHost = "login.epo.org"

// isLoginURL reports whether u belongs to an interactive OAuth login: the EPO
// login host (any case, port or trailing dot) or an OAuth2 path on any host.
func isLoginURL(u *url.URL) bool {
	host := strings.TrimSuffix(u.Hostname(), ".")
	return strings.EqualFold(host, loginHost) || strings.Contains(u.Path, "/oauth2/")
}

// refuseLoginRedirect stops BDDS from redirecting an unauthenticated request
// to the interactive EPO login page, which would otherwise be fetched and fail
// to decode. Other redirects (for example to file storage) are followed.
func refuseLoginRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		// A redirect loop does not resolve itself on retry.
		return &nonRetryableError{err: errors.New("stopped after 10 redirects")}
	}
	// The token request starts on the login host itself; only a redirect
	// from the API into a login flow means the credentials are missing.
	if isLoginURL(req.URL) && !isLoginURL(via[0].URL) {
		status := http.StatusFound
		if req.Response != nil {
			status = req.Response.StatusCode
		}
		return &AuthError{StatusCode: status, Message: "EPO BDDS requires credentials: the request was redirected to the EPO login"}
	}
	return nil
}

// checkForeignHTML fails a download whose redirects ended on another host
// with an HTML page instead of the file.
func checkForeignHTML(apiHost string, resp *http.Response) error {
	if resp.Request == nil || strings.EqualFold(resp.Request.URL.Host, apiHost) {
		return nil
	}
	mt, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if mt != "text/html" {
		return nil
	}
	if isLoginURL(resp.Request.URL) {
		return &AuthError{StatusCode: resp.StatusCode, Message: "EPO BDDS requires credentials: the download was redirected to a login page"}
	}
	return &nonRetryableError{err: fmt.Errorf("download was redirected to %s and returned an HTML page instead of the file", resp.Request.URL.Host)}
}

// authRequestEditor adds authentication and user agent to requests
func (c *Client) authRequestEditor(ctx context.Context, req *http.Request) error {
	// Without credentials the request goes out unauthenticated; BDDS answers
	// with a login redirect, which refuseLoginRedirect reports as *AuthError.
	if c.config.Username != "" && c.config.Password != "" {
		// Ensure we have a valid token
		token, err := c.ensureValidToken(ctx)
		if err != nil {
			return fmt.Errorf("authentication failed: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}

	req.Header.Set("User-Agent", c.config.UserAgent)
	return nil
}

// ensureValidToken returns a valid token, refreshing it if expired. All access
// to the cached token state is guarded by tokenMu so it is safe to call from
// concurrent requests.
func (c *Client) ensureValidToken(ctx context.Context) (string, error) {
	// Skip if no credentials configured
	if c.config.Username == "" || c.config.Password == "" {
		return "", nil
	}

	c.tokenMu.Lock()
	defer c.tokenMu.Unlock()

	// Check if token exists and is still valid
	if c.token != "" && time.Now().Add(tokenRefreshBuffer).Before(c.tokenExpiry) {
		return c.token, nil
	}

	// Need to authenticate or refresh
	if err := c.authenticateLocked(ctx); err != nil {
		return "", err
	}
	return c.token, nil
}

// clearToken invalidates the cached token so the next request re-authenticates.
func (c *Client) clearToken() {
	c.tokenMu.Lock()
	defer c.tokenMu.Unlock()
	c.token = ""
	c.tokenExpiry = time.Time{}
}

// authenticateLocked performs OAuth2 password grant authentication. The caller
// must hold tokenMu.
func (c *Client) authenticateLocked(ctx context.Context) error {
	const (
		oauthURL = "https://login.epo.org/oauth2/aus3up3nz0N133c0V417/v1/token"
		clientID = "MG9hM3VwZG43YW41cE1JOE80MTc="
	)

	data := url.Values{
		"grant_type": {"password"},
		"username":   {c.config.Username},
		"password":   {c.config.Password},
		"scope":      {"openid"},
	}

	req, err := http.NewRequestWithContext(ctx, "POST", oauthURL, strings.NewReader(data.Encode()))
	if err != nil {
		return fmt.Errorf("failed to create auth request: %w", err)
	}

	req.Header.Set("Authorization", "Basic "+clientID)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("auth request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return &AuthError{
			StatusCode: resp.StatusCode,
			Message:    string(body),
		}
	}

	var tokenResp generated.TokenResponse
	if err := readJSON(resp.Body, &tokenResp); err != nil {
		return fmt.Errorf("failed to parse token response: %w", err)
	}

	ttl := defaultTokenTTL
	if tokenResp.ExpiresIn > 0 {
		ttl = time.Duration(tokenResp.ExpiresIn) * time.Second
	}

	c.token = tokenResp.AccessToken
	c.tokenExpiry = time.Now().Add(ttl)

	return nil
}

// retryableRequest wraps requests with retry logic. It only retries transient
// failures (network errors, 5xx, 429) and 401s (after clearing the token to
// force re-authentication). Other 4xx responses are returned immediately. The
// backoff wait honours context cancellation.
func (c *Client) retryableRequest(ctx context.Context, fn func() error) error {
	return c.retry(ctx, fn, nil)
}

// retry runs fn until it succeeds, fails permanently or the budget is used up.
// Config.MaxRetries bounds consecutive failed attempts. progressed, if set,
// reports whether the attempt that just failed still got somewhere (a download
// stream that delivered data before it broke): such a failure starts the count
// of consecutive failures over, at most Config.MaxResumes times per call.
func (c *Client) retry(ctx context.Context, fn func() error, progressed func() bool) error {
	maxRetries := max(c.config.MaxRetries, 0)
	maxResumes := max(c.config.MaxResumes, 0)

	var lastErr error
	unauthorized := false // the previous attempt failed with a 401
	attempts, failures, resumes := 0, 0, 0
	for {
		attempts++
		err := fn()
		if err == nil {
			return nil
		}
		lastErr = err

		retry, after := c.classifyRetry(err)
		if !retry {
			break
		}
		if progressed != nil && progressed() && resumes < maxResumes {
			resumes++
			failures = 0
		} else if failures == maxRetries {
			break
		} else {
			failures++
		}

		// On 401, force re-auth by clearing the cached token. A call may
		// outlive a token more than once, so this is not limited per call,
		// but a second 401 in a row, with a fresh token, means the
		// credentials or subscription are rejected, which is permanent.
		var authErr *AuthError
		is401 := errors.As(err, &authErr) && authErr.StatusCode == http.StatusUnauthorized
		if is401 {
			if unauthorized {
				break
			}
			c.clearToken()
		}
		unauthorized = is401

		wait := time.Duration(max(failures, 1)) * c.config.RetryDelay
		if after > wait {
			wait = after
		}

		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return fmt.Errorf("failed after %d attempt(s): %w", attempts, lastErr)
}

// classifyRetry reports whether err is transient and should be retried, plus an
// optional minimum wait (e.g. a Retry-After hint from a rate-limit response).
func (c *Client) classifyRetry(err error) (retry bool, after time.Duration) {
	var permanent *nonRetryableError
	if errors.As(err, &permanent) {
		return false, 0
	}

	var authErr *AuthError
	if errors.As(err, &authErr) {
		return authErr.StatusCode == http.StatusUnauthorized, 0
	}

	var rateErr *RateLimitError
	if errors.As(err, &rateErr) {
		return true, time.Duration(rateErr.RetryAfter) * time.Second
	}

	var statusErr *statusError
	if errors.As(err, &statusErr) {
		// Retry server errors; never retry other 4xx.
		return statusErr.StatusCode >= 500, 0
	}

	var notFound *NotFoundError
	if errors.As(err, &notFound) {
		return false, 0
	}

	// Network/transport errors and anything else unexpected: retry.
	return true, 0
}

// parseRetryAfter parses a Retry-After header value (delay seconds form only).
func parseRetryAfter(v string) int {
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && secs > 0 {
		return secs
	}
	return 0
}

// statusToError maps a non-2xx HTTP status to a typed error: 401 -> *AuthError,
// 429 -> *RateLimitError (honouring Retry-After), everything else -> *statusError.
func statusToError(code int, header http.Header, body []byte) error {
	switch code {
	case http.StatusUnauthorized:
		return &AuthError{StatusCode: code, Message: string(body)}
	case http.StatusTooManyRequests:
		after := 0
		if header != nil {
			after = parseRetryAfter(header.Get("Retry-After"))
		}
		return &RateLimitError{RetryAfter: after}
	default:
		return &statusError{StatusCode: code, Body: string(body)}
	}
}

// ListProducts returns all available BDDS products
func (c *Client) ListProducts(ctx context.Context) ([]*Product, error) {
	var result []*Product
	err := c.retryableRequest(ctx, func() error {
		resp, err := c.generatedClient.ListProductsWithResponse(ctx)
		if err != nil {
			return err
		}

		if resp.StatusCode() != http.StatusOK {
			return statusToError(resp.StatusCode(), resp.HTTPResponse.Header, resp.Body)
		}

		if resp.JSON200 == nil {
			return fmt.Errorf("empty response body")
		}

		result = make([]*Product, len(*resp.JSON200))
		for i, p := range *resp.JSON200 {
			result[i] = &Product{
				ID:          p.Id,
				Name:        p.Name,
				Description: p.Description,
			}
		}
		return nil
	})

	return result, err
}

// GetProduct returns detailed information about a specific product including deliveries
func (c *Client) GetProduct(ctx context.Context, productID int) (*ProductWithDeliveries, error) {
	var result *ProductWithDeliveries
	err := c.retryableRequest(ctx, func() error {
		resp, err := c.generatedClient.GetProductWithResponse(ctx, productID)
		if err != nil {
			return err
		}

		if resp.StatusCode() == http.StatusNotFound {
			return &NotFoundError{
				Resource: "product",
				ID:       fmt.Sprintf("%d", productID),
			}
		}

		if resp.StatusCode() != http.StatusOK {
			return statusToError(resp.StatusCode(), resp.HTTPResponse.Header, resp.Body)
		}

		if resp.JSON200 == nil {
			return fmt.Errorf("empty response body")
		}

		p := resp.JSON200
		result = &ProductWithDeliveries{
			ID:          p.Id,
			Name:        p.Name,
			Description: p.Description,
			Deliveries:  make([]*Delivery, len(p.Deliveries)),
		}

		for i, d := range p.Deliveries {
			delivery := &Delivery{
				DeliveryID:                  d.DeliveryId,
				DeliveryName:                d.DeliveryName,
				DeliveryPublicationDatetime: d.DeliveryPublicationDatetime,
				DeliveryExpiryDatetime:      d.DeliveryExpiryDatetime,
				Files:                       make([]*DeliveryFile, len(d.Files)),
			}

			for j, f := range d.Files {
				delivery.Files[j] = &DeliveryFile{
					FileID:                  f.FileId,
					FileName:                f.FileName,
					FileSize:                f.FileSize,
					FileChecksum:            f.FileChecksum,
					FilePublicationDatetime: f.FilePublicationDatetime,
				}
			}

			result.Deliveries[i] = delivery
		}

		return nil
	})

	return result, err
}

// GetProductByName finds a product by name
func (c *Client) GetProductByName(ctx context.Context, name string) (*Product, error) {
	products, err := c.ListProducts(ctx)
	if err != nil {
		return nil, err
	}

	for _, p := range products {
		if strings.EqualFold(p.Name, name) {
			return p, nil
		}
	}

	return nil, &NotFoundError{
		Resource: "product",
		ID:       name,
	}
}

// GetLatestDelivery returns the most recent delivery for a product
func (c *Client) GetLatestDelivery(ctx context.Context, productID int) (*Delivery, error) {
	product, err := c.GetProduct(ctx, productID)
	if err != nil {
		return nil, err
	}

	if len(product.Deliveries) == 0 {
		return nil, &NotFoundError{
			Resource: "delivery",
			ID:       fmt.Sprintf("product %d has no deliveries", productID),
		}
	}

	// Find the latest data delivery. EPO mixes administrative/notification
	// deliveries (e.g. "NOTIFICATION: NEW DTD ...") into the same list; those are
	// noisy and not representative of the product's actual data, so prefer real
	// data deliveries and only fall back to the overall latest if none qualify.
	var latest, latestData *Delivery
	for _, d := range product.Deliveries {
		if latest == nil || d.DeliveryPublicationDatetime.After(latest.DeliveryPublicationDatetime) {
			latest = d
		}
		if isNotificationDelivery(d.DeliveryName) {
			continue
		}
		if latestData == nil || d.DeliveryPublicationDatetime.After(latestData.DeliveryPublicationDatetime) {
			latestData = d
		}
	}

	if latestData != nil {
		return latestData, nil
	}
	return latest, nil
}

// isNotificationDelivery reports whether a delivery is an administrative or
// notification entry rather than an actual data delivery.
func isNotificationDelivery(name string) bool {
	upper := strings.ToUpper(name)
	for _, marker := range []string{"NOTIFICATION", "INFO:", "ANNOUNCEMENT"} {
		if strings.Contains(upper, marker) {
			return true
		}
	}
	return false
}
