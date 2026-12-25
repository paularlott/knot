package rest

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/paularlott/knot/build"
	"github.com/paularlott/knot/internal/util/netrestrictenv"

	"github.com/shamaton/msgpack/v3"
	"golang.org/x/net/http2"
)

const (
	ContentTypeJSON    = "application/json"
	ContentTypeMsgPack = "application/msgpack"
)

// decodeJSON decodes a JSON response body. Numbers landing in an interface{}
// arrive as json.Number rather than float64, so an integer the server sent
// stays an integer for callers that convert the result dynamically (the
// scriptling transports); decoding into concrete types is unaffected.
func decodeJSON(body io.Reader, response interface{}) error {
	dec := json.NewDecoder(body)
	dec.UseNumber()
	return dec.Decode(response)
}

// RESTClient interface for both HTTP and Mux clients
type RESTClient interface {
	Get(ctx context.Context, path string, response interface{}) (int, error)
	Post(ctx context.Context, path string, request interface{}, response interface{}, successCode int) (int, error)
	Put(ctx context.Context, path string, request interface{}, response interface{}, successCode int) (int, error)
	Delete(ctx context.Context, path string, request interface{}, response interface{}, successCode int) (int, error)
	PostJSON(ctx context.Context, path string, request interface{}, response interface{}, successCode int) (int, error)
	PutJSON(ctx context.Context, path string, request interface{}, response interface{}, successCode int) (int, error)
	GetJSON(ctx context.Context, path string, response interface{}) (int, error)
	SetTimeout(timeout time.Duration) RESTClient
	SetContentType(contentType string) RESTClient
	SetAccept(accept ...string) RESTClient
	SetUserAgent(userAgent string) RESTClient
	AppendUserAgent(userAgent string) RESTClient
	SetResponseCheck(check func(*http.Response) error) RESTClient
	SetAuthToken(token string) RESTClient
	SetTokenKey(key string) RESTClient
	SetTokenFormat(format string) RESTClient
	SetHeader(key, value string) RESTClient
	DeleteHeader(key string) RESTClient
	ClearHeaders() RESTClient
	GetBaseURL() string
	GetAuthToken() string
	SetBaseUrl(baseURL string) (RESTClient, error)
}

// RawClient is a client that can send a raw request body with extra headers
// and hand back the unread response. HTTPClient and MuxClient both are.
type RawClient interface {
	DoRaw(ctx context.Context, method string, path string, body io.Reader, size int64, headers map[string]string) (*http.Response, error)
}

type HTTPClient struct {
	baseURL     *url.URL
	token       string
	tokenKey    string
	tokenFormat string
	userAgent   string
	contentType string
	HTTPClient  *http.Client
	headers     map[string]string
	accept      []string

	// socketPath is the unix socket a container runtime client talks
	// over, "" for TCP and for ordinary clients.
	socketPath string

	// responseCheck, when set, vets every reply before it's read; an error
	// fails the request.
	responseCheck func(*http.Response) error
}

// SetResponseCheck vets every reply with check before it's read.
func (c *HTTPClient) SetResponseCheck(check func(*http.Response) error) RESTClient {
	c.responseCheck = check
	return c
}

type noTimeoutKey struct{}

// WithoutTimeout marks a request's context so the client's timeout does not
// apply to it, for a call that may rightly take longer, such as a command
// run with a timeout of its own: only ctx bounds it.
func WithoutTimeout(ctx context.Context) context.Context {
	return context.WithValue(ctx, noTimeoutKey{}, true)
}

// do sends req, applying the response check.
func (c *HTTPClient) do(req *http.Request) (*http.Response, error) {
	client := c.HTTPClient
	if req.Context().Value(noTimeoutKey{}) != nil && client.Timeout != 0 {
		unbounded := *client
		unbounded.Timeout = 0
		client = &unbounded
	}
	resp, err := client.Do(req)
	if err != nil || c.responseCheck == nil {
		return resp, err
	}
	if err := c.responseCheck(resp); err != nil {
		resp.Body.Close()
		return nil, err
	}
	return resp, nil
}

func NewClient(baseURL string, token string, insecureSkipVerify bool) (*HTTPClient, error) {
	parsed, err := url.Parse(baseURL)
	if err != nil {
		return nil, fmt.Errorf("invalid base URL: %s, error: %v", baseURL, err)
	}

	httpClient := &HTTPClient{
		baseURL:     parsed,
		token:       token,
		tokenKey:    "Authorization",
		tokenFormat: "Bearer %s",
		userAgent:   "knot v" + build.Version,
		contentType: ContentTypeJSON,
		HTTPClient: &http.Client{
			Timeout: 10 * time.Second,
		},
		headers: make(map[string]string),
		accept:  []string{ContentTypeJSON, ContentTypeMsgPack},
	}

	httpClient.HTTPClient.Transport = &http.Transport{
		// In a restricted space the server is only reachable through the
		// agent's egress proxy; everywhere else this is no proxy, as before.
		Proxy:               netrestrictenv.Proxy,
		TLSClientConfig:     &tls.Config{InsecureSkipVerify: insecureSkipVerify},
		MaxConnsPerHost:     32 * 2,
		MaxIdleConns:        32 * 2,
		MaxIdleConnsPerHost: 32,
		IdleConnTimeout:     30 * time.Second,
		ForceAttemptHTTP2:   true,
		// A server that goes without closing its connections, as when its IP
		// moves to another machine, is noticed by a ping it doesn't answer.
		// Otherwise requests keep using the dead connection until the system
		// gives up on it, about 16 minutes on Linux.
		HTTP2: &http.HTTP2Config{SendPingTimeout: 15 * time.Second, PingTimeout: 15 * time.Second},
	}

	// Configure HTTP/2 support on the transport
	if err := http2.ConfigureTransport(httpClient.HTTPClient.Transport.(*http.Transport)); err != nil {
		return nil, fmt.Errorf("failed to configure HTTP/2: %w", err)
	}

	// In a restricted space the server URL itself is reached as plain HTTP
	// through the egress proxy and served in process by the server.
	netrestrictenv.ConfigureServerTransport(httpClient.HTTPClient.Transport.(*http.Transport), parsed)

	return httpClient, nil
}

func (c *HTTPClient) Close() {
	c.HTTPClient.CloseIdleConnections()
}

// parseDockerHost splits a Docker-style host string into (socketPath, isTCP, tcpBaseURL).
// Supported formats:
//
//	""                          → unix:///var/run/docker.sock
//	"unix:///path/to/sock"      → Unix socket at /path/to/sock
//	"tcp://host:port"           → TCP, base URL = http://host:port
//	"http://host:port"          → TCP, base URL = http://host:port
//	"https://host:port"         → TCP, base URL = https://host:port
func parseDockerHost(host string) (socketPath string, isTCP bool, tcpBaseURL string) {
	if host == "" {
		return "/var/run/docker.sock", false, ""
	}
	if strings.HasPrefix(host, "unix://") {
		return strings.TrimPrefix(host, "unix://"), false, ""
	}
	if strings.HasPrefix(host, "tcp://") {
		return "", true, "http://" + strings.TrimPrefix(host, "tcp://")
	}
	// http:// or https://
	return "", true, host
}

// NewUnixSocketClient creates an HTTPClient that communicates over a Unix socket
// or plain TCP, depending on the host string format (same formats Docker accepts).
// No TLS, no HTTP/2 — Docker/Podman sockets don't use them. No proxy either:
// the runtime is never reached through one.
func NewUnixSocketClient(host string) (*HTTPClient, error) {
	socketPath, isTCP, tcpBaseURL := parseDockerHost(host)

	var baseURL string
	var transport *http.Transport

	if isTCP {
		baseURL = tcpBaseURL
		transport = &http.Transport{
			MaxConnsPerHost:     32,
			MaxIdleConns:        32,
			MaxIdleConnsPerHost: 32,
			IdleConnTimeout:     30 * time.Second,
		}
	} else {
		baseURL = "http://localhost"
		transport = &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", socketPath)
			},
			MaxConnsPerHost:     32,
			MaxIdleConns:        32,
			MaxIdleConnsPerHost: 32,
			IdleConnTimeout:     30 * time.Second,
		}
	}

	parsed, err := url.Parse(baseURL)
	if err != nil {
		return nil, fmt.Errorf("invalid base URL: %s, error: %v", baseURL, err)
	}

	return &HTTPClient{
		baseURL:     parsed,
		tokenKey:    "Authorization",
		tokenFormat: "Bearer %s",
		userAgent:   "knot v" + build.Version,
		contentType: ContentTypeJSON,
		HTTPClient: &http.Client{
			Timeout:   10 * time.Second,
			Transport: transport,
		},
		headers:    make(map[string]string),
		accept:     []string{ContentTypeJSON},
		socketPath: socketPath,
	}, nil
}

// UnixSocketPath is the unix socket the client talks over, or "" when it
// talks TCP.
func (c *HTTPClient) UnixSocketPath() string {
	return c.socketPath
}

// IsUnixSocketHost reports whether a Docker-style host string names a unix
// socket (the default when empty) rather than a TCP endpoint.
func IsUnixSocketHost(host string) bool {
	_, isTCP, _ := parseDockerHost(host)
	return !isTCP
}

func (c *HTTPClient) SetTimeout(timeout time.Duration) RESTClient {
	c.HTTPClient.Timeout = timeout
	return c
}

func (c *HTTPClient) SetContentType(contentType string) RESTClient {
	c.contentType = contentType
	return c
}

func (c *HTTPClient) SetAccept(accept ...string) RESTClient {
	c.accept = accept
	return c
}

func (c *HTTPClient) SetUserAgent(userAgent string) RESTClient {
	c.userAgent = userAgent
	return c
}

func (c *HTTPClient) SetBaseUrl(baseURL string) (RESTClient, error) {
	parsedURL, err := url.Parse(baseURL)
	if err != nil {
		return nil, fmt.Errorf("invalid base URL: %s, error: %v", baseURL, err)
	}

	c.baseURL = parsedURL

	return c, nil
}

func (c *HTTPClient) AppendUserAgent(userAgent string) RESTClient {
	c.userAgent = strings.TrimSpace(c.userAgent + " " + userAgent)
	return c
}

func (c *HTTPClient) SetAuthToken(token string) RESTClient {
	c.token = token
	return c
}

func (c *HTTPClient) SetTokenKey(key string) RESTClient {
	c.tokenKey = key
	return c
}

func (c *HTTPClient) SetTokenFormat(format string) RESTClient {
	c.tokenFormat = format
	return c
}

func (c *HTTPClient) SetHeader(key, value string) RESTClient {
	c.headers[key] = value
	return c
}

func (c *HTTPClient) DeleteHeader(key string) RESTClient {
	delete(c.headers, key)
	return c
}

func (c *HTTPClient) ClearHeaders() RESTClient {
	c.headers = make(map[string]string)
	return c
}

func (c *HTTPClient) GetBaseURL() string {
	return c.baseURL.String()
}

func (c *HTTPClient) GetAuthToken() string {
	return c.token
}

func (c *HTTPClient) setHeaders(req *http.Request) {
	req.Header.Set("Accept", strings.Join(c.accept, ", "))
	req.Header.Set("Content-Type", c.contentType)
	req.Header.Set("User-Agent", c.userAgent)
	if c.token != "" {
		req.Header.Set(c.tokenKey, fmt.Sprintf(c.tokenFormat, c.token))
	}

	// Add custom headers
	for key, value := range c.headers {
		req.Header.Set(key, value)
	}
}

func (c *HTTPClient) Get(ctx context.Context, path string, response interface{}) (int, error) {
	rel, err := url.Parse(path)
	if err != nil {
		return 0, fmt.Errorf("invalid path: %s, error: %v", path, err)
	}

	u := c.baseURL.ResolveReference(rel)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return 0, err
	}

	c.setHeaders(req)
	resp, err := c.do(req)
	if err != nil {
		return 0, err
	}

	defer resp.Body.Close()

	if resp.StatusCode >= http.StatusBadRequest {
		bodyBytes, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, c.httpError(resp.StatusCode, http.MethodGet, path, bodyBytes)
	}

	if response != nil {
		err = decodeBody(resp.Header.Get("Content-Type"), resp.Body, response)
	}
	return resp.StatusCode, err
}

func (c *HTTPClient) SendData(ctx context.Context, method string, path string, request interface{}, response interface{}, successCode int) (int, error) {
	var data []byte
	var err error

	rel, err := url.Parse(path)
	if err != nil {
		return 0, fmt.Errorf("invalid path: %s, error: %v", path, err)
	}

	u := c.baseURL.ResolveReference(rel)

	data, err = encodeBody(c.contentType, request)
	if err != nil {
		return 0, err
	}

	req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(data))
	if err != nil {
		return 0, err
	}

	c.setHeaders(req)
	resp, err := c.do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	if (successCode == 0 && resp.StatusCode >= http.StatusBadRequest) || (successCode > 0 && resp.StatusCode != successCode) {
		bodyBytes, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, c.httpError(resp.StatusCode, method, path, bodyBytes)
	}

	if response != nil {
		err = decodeBody(resp.Header.Get("Content-Type"), resp.Body, response)
		if err != nil {
			return resp.StatusCode, err
		}
	}
	return resp.StatusCode, nil
}

// httpError builds an HTTPError for a failed request made by this client.
func (c *HTTPClient) httpError(statusCode int, method, path string, body []byte) *HTTPError {
	he := NewHTTPError(statusCode, method, path, body)
	if c.baseURL != nil && c.baseURL.Host != "" {
		he.Server = (&url.URL{Scheme: c.baseURL.Scheme, Host: c.baseURL.Host}).String()
	}
	return he
}

// errorMessageFromBody returns a human-readable error message from a response
// body. knot's API returns errors as {"error": "..."} in either msgpack or
// JSON (depending on the client's content type); decode that envelope so the
// message is readable instead of dumping raw bytes (e.g. msgpack) into the
// error string. Falls back to the raw body when decoding fails or the shape
// doesn't match. The encoding is sniffed from the first byte: '{' → JSON,
// otherwise msgpack.
func errorMessageFromBody(body []byte) string {
	type errBody struct {
		Error string `json:"error" msgpack:"error"`
	}
	if len(body) > 0 {
		var eb errBody
		var err error
		if body[0] == '{' {
			err = json.Unmarshal(body, &eb)
		} else {
			err = msgpack.Unmarshal(body, &eb)
		}
		if err == nil && eb.Error != "" {
			return eb.Error
		}
	}
	return string(body)
}

// SendDataWithContentType sends a request with a specific content type (thread-safe)
func (c *HTTPClient) SendDataWithContentType(ctx context.Context, method string, path string, request interface{}, response interface{}, successCode int, contentType string) (int, error) {
	return c.SendDataWithContentTypeAndAccept(ctx, method, path, request, response, successCode, contentType, strings.Join(c.accept, ", "))
}

// SendDataWithContentTypeAndAccept sends a request with specific content type and accept header (thread-safe)
func (c *HTTPClient) SendDataWithContentTypeAndAccept(ctx context.Context, method string, path string, request interface{}, response interface{}, successCode int, contentType string, accept string) (int, error) {
	var data []byte
	var err error

	rel, err := url.Parse(path)
	if err != nil {
		return 0, fmt.Errorf("invalid path: %s, error: %v", path, err)
	}

	u := c.baseURL.ResolveReference(rel)

	data, err = encodeBody(contentType, request)
	if err != nil {
		return 0, err
	}

	req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(data))
	if err != nil {
		return 0, err
	}

	// Set headers with custom content type and accept
	req.Header.Set("Accept", accept)
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("User-Agent", c.userAgent)
	if c.token != "" {
		req.Header.Set(c.tokenKey, fmt.Sprintf(c.tokenFormat, c.token))
	}

	// Add custom headers
	for key, value := range c.headers {
		req.Header.Set(key, value)
	}

	resp, err := c.do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	if (successCode == 0 && resp.StatusCode >= http.StatusBadRequest) || (successCode > 0 && resp.StatusCode != successCode) {
		bodyBytes, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, c.httpError(resp.StatusCode, method, path, bodyBytes)
	}

	if response != nil {
		err = decodeBody(resp.Header.Get("Content-Type"), resp.Body, response)
		if err != nil {
			return resp.StatusCode, err
		}
	}
	return resp.StatusCode, nil
}

func (c *HTTPClient) Post(ctx context.Context, path string, request interface{}, response interface{}, successCode int) (int, error) {
	return c.SendData(ctx, http.MethodPost, path, request, response, successCode)
}

func (c *HTTPClient) PostWithContentType(ctx context.Context, path string, request interface{}, response interface{}, successCode int, contentType string) (int, error) {
	return c.SendDataWithContentType(ctx, http.MethodPost, path, request, response, successCode, contentType)
}

// PostJSON sends a POST request with JSON content type and JSON accept header (thread-safe)
func (c *HTTPClient) PostJSON(ctx context.Context, path string, request interface{}, response interface{}, successCode int) (int, error) {
	return c.SendDataWithContentTypeAndAccept(ctx, http.MethodPost, path, request, response, successCode, ContentTypeJSON, ContentTypeJSON)
}

// PutJSON sends a PUT request with JSON content type and JSON accept header (thread-safe)
func (c *HTTPClient) PutJSON(ctx context.Context, path string, request interface{}, response interface{}, successCode int) (int, error) {
	return c.SendDataWithContentTypeAndAccept(ctx, http.MethodPut, path, request, response, successCode, ContentTypeJSON, ContentTypeJSON)
}

// GetJSON sends a GET request with JSON accept header (thread-safe)
func (c *HTTPClient) GetJSON(ctx context.Context, path string, response interface{}) (int, error) {
	rel, err := url.Parse(path)
	if err != nil {
		return 0, fmt.Errorf("invalid path: %s, error: %v", path, err)
	}

	u := c.baseURL.ResolveReference(rel)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return 0, err
	}

	// Set headers with JSON accept
	req.Header.Set("Accept", ContentTypeJSON)
	req.Header.Set("User-Agent", c.userAgent)
	if c.token != "" {
		req.Header.Set(c.tokenKey, fmt.Sprintf(c.tokenFormat, c.token))
	}

	// Add custom headers
	for key, value := range c.headers {
		req.Header.Set(key, value)
	}

	resp, err := c.do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= http.StatusBadRequest {
		bodyBytes, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, c.httpError(resp.StatusCode, http.MethodGet, path, bodyBytes)
	}

	if response != nil {
		err = decodeJSON(resp.Body, response)
	}
	return resp.StatusCode, err
}

func (c *HTTPClient) Put(ctx context.Context, path string, request interface{}, response interface{}, successCode int) (int, error) {
	return c.SendData(ctx, http.MethodPut, path, request, response, successCode)
}

func (c *HTTPClient) PutWithContentType(ctx context.Context, path string, request interface{}, response interface{}, successCode int, contentType string) (int, error) {
	return c.SendDataWithContentType(ctx, http.MethodPut, path, request, response, successCode, contentType)
}

func (c *HTTPClient) Delete(ctx context.Context, path string, request interface{}, response interface{}, successCode int) (int, error) {
	return c.SendData(ctx, http.MethodDelete, path, request, response, successCode)
}

type StreamResponseFunc func(chunk interface{}) (isDone bool, err error)

// Core streaming logic - single implementation, no generics, no reflection
func (c *HTTPClient) streamDataCore(
	ctx context.Context,
	method string,
	path string,
	request interface{},
	fn StreamResponseFunc,
	createChunk func() interface{}, // Factory function to create typed chunks
) error {
	// Marshal request based on content type
	var data []byte
	var err error

	data, err = encodeBody(c.contentType, request)
	if err != nil {
		return fmt.Errorf("failed to marshal request: %w", err)
	}

	// Build URL
	rel, err := url.Parse(path)
	if err != nil {
		return fmt.Errorf("invalid path: %s, error: %v", path, err)
	}
	u := c.baseURL.ResolveReference(rel)

	// Create request
	req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}

	// Set headers
	c.setHeaders(req)

	// For streaming requests, we need to temporarily disable the client timeout
	// and rely on the context for cancellation instead
	originalTimeout := c.HTTPClient.Timeout
	c.HTTPClient.Timeout = 0 // Disable timeout for streaming

	// Make request
	resp, err := c.do(req)

	// Restore original timeout
	c.HTTPClient.Timeout = originalTimeout

	if err != nil {
		return fmt.Errorf("failed to make request: %w", err)
	}
	defer resp.Body.Close()

	// Check status code
	if resp.StatusCode >= http.StatusBadRequest {
		bodyBytes, _ := io.ReadAll(resp.Body)
		return c.httpError(resp.StatusCode, method, path, bodyBytes)
	}

	// SSE streaming logic
	scanner := bufio.NewScanner(resp.Body)

	for scanner.Scan() {
		// Check context cancellation
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		line := strings.TrimSpace(scanner.Text())

		// Skip empty lines
		if line == "" {
			continue
		}

		// Handle different SSE line types
		var data string
		if strings.HasPrefix(line, "data: ") {
			data = strings.TrimPrefix(line, "data: ")
		} else if strings.HasPrefix(line, "data:") {
			// Handle case without space after colon
			data = strings.TrimPrefix(line, "data:")
		} else {
			// Skip non-data lines (event:, id:, retry:, etc.)
			continue
		}

		// Trim any remaining whitespace
		data = strings.TrimSpace(data)

		// Skip empty data
		if data == "" {
			continue
		}

		// Check for end marker
		if data == "[DONE]" {
			break
		}

		// Create new instance using factory function
		chunk := createChunk()

		// SSE always uses JSON
		if err := json.Unmarshal([]byte(data), chunk); err != nil {
			// Skip malformed chunks
			continue
		}

		// Call handler function
		isDone, err := fn(chunk)
		if err != nil {
			return err
		}

		// Check if caller indicates we're done
		if isDone {
			break
		}
	}

	return scanner.Err()
}

// Define a constraint for pointer types
type Pointer[T any] interface {
	*T
}

// Thin generic wrapper - only this small function is duplicated per type
func StreamData[P Pointer[T], T any](
	c *HTTPClient,
	ctx context.Context,
	method string,
	path string,
	request interface{},
	fn func(P) (bool, error),
) error {
	return c.streamDataCore(ctx, method, path, request,
		func(chunk interface{}) (bool, error) {
			return fn(chunk.(P))
		},
		func() interface{} {
			// P is *T, so new(T) gives us *T directly
			return new(T)
		})
}

// DoRaw sends a request with a streamed body and returns the raw response,
// leaving the body for the caller to read and close. size is the body length,
// -1 if unknown. Unlike the JSON helpers it applies no overall timeout, so
// large transfers are bounded only by ctx.
func (c *HTTPClient) DoRaw(ctx context.Context, method string, path string, body io.Reader, size int64, headers map[string]string) (*http.Response, error) {
	rel, err := url.Parse(path)
	if err != nil {
		return nil, fmt.Errorf("invalid path: %s, error: %v", path, err)
	}
	u := c.baseURL.ResolveReference(rel)

	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.ContentLength = size
	}

	c.setHeaders(req)
	if body == nil {
		req.Header.Del("Content-Type")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	client := &http.Client{Transport: c.HTTPClient.Transport}
	resp, err := client.Do(req)
	if err != nil || c.responseCheck == nil {
		return resp, err
	}
	if err := c.responseCheck(resp); err != nil {
		resp.Body.Close()
		return nil, err
	}
	return resp, nil
}

// DecodeResponse turns a non-2xx response into an error carrying the server's
// message, otherwise decodes the body into response when it is not nil.
func DecodeResponse(resp *http.Response, response interface{}) error {
	if resp.StatusCode >= http.StatusMultipleChoices {
		bodyBytes, _ := io.ReadAll(resp.Body)
		var method, path string
		if resp.Request != nil {
			method = resp.Request.Method
			if resp.Request.URL != nil {
				path = resp.Request.URL.Path
			}
		}
		he := NewHTTPError(resp.StatusCode, method, path, bodyBytes)
		if resp.Request != nil && resp.Request.URL != nil {
			he.Server = (&url.URL{Scheme: resp.Request.URL.Scheme, Host: resp.Request.URL.Host}).String()
		}
		return he
	}
	if response == nil {
		return nil
	}
	return decodeBody(resp.Header.Get("Content-Type"), resp.Body, response)
}
