package toolsclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// DefaultUserAgent is sent on every request unless overridden via
// WithUserAgent.
const DefaultUserAgent = "ds-go-tools-client/1"

// Client is the HTTP client ds-mcp uses to talk to ds-tools. It is
// safe for concurrent use by multiple goroutines.
//
// Client does not hold authentication state. The caller passes a
// bearer token per call (ds-mcp threads the inbound user's JWT
// through). An empty bearer is forwarded as no Authorization header;
// the server is expected to reject it.
type Client struct {
	baseURL    string
	httpClient *http.Client
	userAgent  string
}

// Option configures a Client at construction time.
type Option func(*Client)

// WithHTTPClient overrides the *http.Client used for calls to DS Tools and
// DS File. Use it to set transports or instrumented round trippers. Its
// Timeout covers a whole request, so a short one also cuts off streams and
// attachment uploads: bound each call with its context instead.
func WithHTTPClient(hc *http.Client) Option {
	return func(c *Client) {
		if hc != nil {
			c.httpClient = hc
		}
	}
}

// WithUserAgent overrides the User-Agent header value.
func WithUserAgent(ua string) Option {
	return func(c *Client) {
		if ua != "" {
			c.userAgent = ua
		}
	}
}

// New returns a Client targeting baseURL. baseURL must include the
// version-prefixed path root, for example
// "https://tools.example.com/tools/v1".
//
// If no WithHTTPClient option is supplied, http.DefaultClient is used. It
// has no timeout: give each call a context with a deadline.
func New(baseURL string, opts ...Option) *Client {
	c := &Client{
		baseURL:    strings.TrimRight(baseURL, "/"),
		httpClient: http.DefaultClient,
		userAgent:  DefaultUserAgent,
	}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// BaseURL returns the configured base URL with any trailing slash removed.
func (c *Client) BaseURL() string { return c.baseURL }

// List fetches a page of the catalogue. Pass sinceVersion="" for the
// first sync; afterwards, pass the previously returned NextPageToken
// (or the highest SourceVersion already cached).
func (c *Client) List(ctx context.Context, bearer, sinceVersion string) (*ListResponse, error) {
	u := c.baseURL + "/tools/"
	if sinceVersion != "" {
		u += "?since_version=" + url.QueryEscape(sinceVersion)
	}
	req, err := c.newJSONRequest(ctx, http.MethodGet, u, bearer, nil)
	if err != nil {
		return nil, err
	}

	var out ListResponse
	if err := c.doJSON(req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Get fetches a single ToolEntry by id.
func (c *Client) Get(ctx context.Context, bearer, toolID string) (*ToolEntry, error) {
	if toolID == "" {
		return nil, &Error{Class: ErrorClassValidation, Message: "tool_id is required"}
	}
	req, err := c.newJSONRequest(ctx, http.MethodGet, c.baseURL+"/tools/"+url.PathEscape(toolID)+"/", bearer, nil)
	if err != nil {
		return nil, err
	}

	var out ToolEntry
	if err := c.doJSON(req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Invoke runs a tool and returns a single InvokeResult. It always
// sends `Accept: application/json`; if the tool is streaming on the
// server, the server collects chunks and returns a single result.
//
// Use InvokeStream when you want to consume progressive chunks.
func (c *Client) Invoke(ctx context.Context, bearer, toolID string, body InvokeRequest) (*InvokeResult, error) {
	req, err := c.newInvokeRequest(ctx, bearer, toolID, body)
	if err != nil {
		return nil, err
	}

	var out InvokeResult
	if err := c.doJSON(req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Admit asks whether the calls in body may be made, and has an approval
// recorded for those that wait for a person. It runs nothing. The answer
// always holds one outcome per call.
func (c *Client) Admit(ctx context.Context, bearer string, body AdmitRequest) (*AdmitResponse, error) {
	n := len(body.Calls)
	if n == 0 || n > MaxAdmitCalls {
		return nil, &Error{Class: ErrorClassValidation, Message: fmt.Sprintf("calls must hold 1 to %d calls", MaxAdmitCalls)}
	}
	req, err := c.newJSONRequest(ctx, http.MethodPost, c.baseURL+"/admit/", bearer, body)
	if err != nil {
		return nil, err
	}
	InvokeRequest{SessionID: body.SessionID}.SetHeaders(req.Header)

	var out AdmitResponse
	if err := c.doJSON(req, &out); err != nil {
		return nil, err
	}
	if len(out.Outcomes) != n || (out.Approvals != nil && len(out.Approvals) != n) {
		return nil, &Error{Class: ErrorClassInternal, Message: "admit response does not answer each call"}
	}
	return &out, nil
}

// newInvokeRequest builds the request Invoke and InvokeStream share.
func (c *Client) newInvokeRequest(ctx context.Context, bearer, toolID string, body InvokeRequest) (*http.Request, error) {
	if toolID == "" {
		return nil, &Error{Class: ErrorClassValidation, Message: "tool_id is required"}
	}
	if body.ToolUseID == "" {
		return nil, &Error{Class: ErrorClassValidation, Message: "tool_use_id is required"}
	}
	req, err := c.newJSONRequest(ctx, http.MethodPost, c.baseURL+"/tools/"+url.PathEscape(toolID)+"/invoke/", bearer, body)
	if err != nil {
		return nil, err
	}
	body.SetHeaders(req.Header)
	return req, nil
}

// newJSONRequest builds a request that accepts JSON and, unless body is
// nil, sends it as JSON.
func (c *Client) newJSONRequest(ctx context.Context, method, u, bearer string, body any) (*http.Request, error) {
	var r io.Reader
	if body != nil {
		buf, err := json.Marshal(body)
		if err != nil {
			return nil, &Error{Class: ErrorClassValidation, Message: "encode request: " + err.Error()}
		}
		r = bytes.NewReader(buf)
	}
	req, err := c.newRequest(ctx, method, u, bearer, r)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	return req, nil
}

// newRequest builds an http.Request with the standard headers applied.
func (c *Client) newRequest(ctx context.Context, method, u, bearer string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, &Error{Class: ErrorClassInternal, Message: "build request: " + err.Error()}
	}
	if c.userAgent != "" {
		req.Header.Set("User-Agent", c.userAgent)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	return req, nil
}

// SetHeaders writes the parts of an invoke that travel as headers. It is for a
// consumer with a transport of its own; Client calls it itself.
func (r InvokeRequest) SetHeaders(h http.Header) {
	for name, value := range map[string]string{
		HeaderSessionID: r.SessionID, HeaderApprovalRef: r.ApprovalRef, HeaderGoalID: r.GoalID, HeaderParent: r.Parent,
	} {
		if value != "" {
			h.Set(name, value)
		}
	}
}

// doJSON performs a JSON request and decodes the 2xx body into out.
// Every failure is an *Error.
func (c *Client) doJSON(req *http.Request, out any) error {
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return mapTransportError(req.Context(), err)
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return parseHTTPError(resp)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return mapTransportError(req.Context(), err)
	}
	// NOTE: unknown fields are *permitted* — older clients must
	// keep working when the server adds non-breaking fields.
	if err := json.Unmarshal(body, out); err != nil {
		return &Error{Class: ErrorClassInternal, Message: "decode response: " + err.Error()}
	}
	return nil
}

// parseHTTPError reads the response body and returns an *Error. The
// caller is responsible for closing resp.Body.
func parseHTTPError(resp *http.Response) error {
	const maxErrBody = 1 << 20 // 1 MiB
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrBody))

	e := &Error{HTTPStatus: resp.StatusCode}
	if len(body) > 0 {
		if jerr := json.Unmarshal(body, e); jerr == nil && e.Class != "" {
			e.HTTPStatus = resp.StatusCode
			return e
		}
	}

	e.Class = ErrorClassFromHTTPStatus(resp.StatusCode)
	if len(body) > 0 {
		e.Message = strings.TrimSpace(string(body))
	} else {
		e.Message = http.StatusText(resp.StatusCode)
	}
	return e
}

// mapTransportError converts a Go HTTP transport error into an *Error.
// Some transports do not surface that the context ended, so ctx is asked
// too.
func mapTransportError(ctx context.Context, err error) error {
	class := ErrorClassUpstreamUnavailable
	switch {
	case errors.Is(err, context.Canceled), errors.Is(ctx.Err(), context.Canceled):
		class = ErrorClassCancelled
	case errors.Is(err, context.DeadlineExceeded), errors.Is(ctx.Err(), context.DeadlineExceeded):
		class = ErrorClassTimeout
	}
	return &Error{Class: class, Message: err.Error()}
}
