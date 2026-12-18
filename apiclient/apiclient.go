package apiclient

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	neturl "net/url"
	"time"

	"github.com/gorilla/websocket"
	"github.com/paularlott/knot/build"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/util/netrestrictenv"
	"github.com/paularlott/knot/internal/util/rest"
)

type ApiClient struct {
	httpClient rest.RESTClient
}

func NewClient(baseURL string, token string, insecureSkipVerify bool) (*ApiClient, error) {
	client, err := rest.NewClient(baseURL, token, insecureSkipVerify)
	if err != nil {
		return nil, err
	}

	// Requests and replies travel as msgpack, which names fields as the
	// JSON does only between a knot command and server of the same minor
	// version, so every reply is checked for that.
	client.SetContentType(rest.ContentTypeMsgPack)
	client.SetAccept(rest.ContentTypeMsgPack, rest.ContentTypeJSON)
	client.SetResponseCheck(checkServerVersion)

	return &ApiClient{
		httpClient: client,
	}, nil
}

// NewMuxClient creates an ApiClient that uses MuxClient for direct API calls
func NewMuxClient(user *model.User) *ApiClient {
	client := rest.NewMuxClient(user)
	client.SetContentType(rest.ContentTypeMsgPack)
	client.SetAccept(rest.ContentTypeMsgPack, rest.ContentTypeJSON)

	return &ApiClient{
		httpClient: client,
	}
}

func (c *ApiClient) SetContentType(contentType string) *ApiClient {
	c.httpClient.SetContentType(contentType)
	return c
}

func (c *ApiClient) AppendUserAgent(userAgent string) *ApiClient {
	c.httpClient.AppendUserAgent(userAgent)
	return c
}

// UseSessionCookie authenticates subsequent calls with the web session as a
// real Cookie header. Cookies survive every proxy and are read by servers
// both older and newer than the custom-header scheme briefly used in between.
// The session goes under both names a server may read it by: an https
// server reads only the __Host- one, others the plain one.
func (c *ApiClient) UseSessionCookie(useCookie bool) *ApiClient {
	c.httpClient.SetTokenKey("Cookie").SetTokenFormat("__Host-" + model.WebSessionCookie + "=%[1]s; " + model.WebSessionCookie + "=%[1]s")
	return c
}

func (c *ApiClient) SetAuthToken(token string) *ApiClient {
	c.httpClient.SetAuthToken(token)
	return c
}

func (c *ApiClient) SetBaseUrl(baseURL string) *ApiClient {
	c.httpClient.SetBaseUrl(baseURL)
	return c
}

func (c *ApiClient) SetTimeout(timeout time.Duration) *ApiClient {
	c.httpClient.SetTimeout(timeout)
	return c
}

func (c *ApiClient) GetBaseURL() string {
	return c.httpClient.GetBaseURL()
}

func (c *ApiClient) GetAuthToken() string {
	return c.httpClient.GetAuthToken()
}

func (c *ApiClient) GetRESTClient() rest.RESTClient {
	return c.httpClient
}

// Do makes an arbitrary API request
func (c *ApiClient) Do(ctx context.Context, method string, path string, requestBody interface{}, responseBody interface{}) (int, error) {
	switch method {
	case "GET":
		return c.httpClient.Get(ctx, path, responseBody)
	case "POST":
		return c.httpClient.Post(ctx, path, requestBody, responseBody, 200)
	case "PUT":
		return c.httpClient.Put(ctx, path, requestBody, responseBody, 200)
	case "DELETE":
		return c.httpClient.Delete(ctx, path, nil, nil, 200)
	default:
		return 0, fmt.Errorf("unsupported HTTP method: %s", method)
	}
}

// DoJSON makes an arbitrary API request using JSON content type and JSON accept header (thread-safe)
func (c *ApiClient) DoJSON(ctx context.Context, method string, path string, requestBody interface{}, responseBody interface{}) (int, error) {
	switch method {
	case "GET":
		return c.httpClient.GetJSON(ctx, path, responseBody)
	case "POST":
		return c.httpClient.PostJSON(ctx, path, requestBody, responseBody, 200)
	case "PUT":
		return c.httpClient.PutJSON(ctx, path, requestBody, responseBody, 200)
	case "DELETE":
		return c.httpClient.Delete(ctx, path, nil, nil, 200)
	default:
		return 0, fmt.Errorf("unsupported HTTP method: %s", method)
	}
}

func (c *ApiClient) GetWebSocketURL() string {
	baseURL := c.httpClient.GetBaseURL()
	if baseURL == "" {
		return ""
	}
	if len(baseURL) > 8 && baseURL[:8] == "https://" {
		return "wss://" + baseURL[8:]
	}
	if len(baseURL) > 7 && baseURL[:7] == "http://" {
		return "ws://" + baseURL[7:]
	}
	return "ws://" + baseURL
}

func (c *ApiClient) ConnectWebSocket(ctx context.Context, url string) (*websocket.Conn, error) {
	token := c.httpClient.GetAuthToken()
	if token == "" {
		return nil, fmt.Errorf("no auth token available")
	}

	header := make(map[string][]string)
	header["Authorization"] = []string{"Bearer " + token}

	dialer := websocket.Dialer{}
	if base, err := neturl.Parse(c.httpClient.GetBaseURL()); err == nil {
		// In a restricted space the server URL is reached as plain HTTP
		// through the egress proxy; elsewhere these are the defaults.
		dialer.Proxy, dialer.NetDialContext, dialer.NetDialTLSContext = netrestrictenv.ServerDialers(base, dialer.TLSClientConfig)
	}
	ws, _, err := dialer.DialContext(ctx, url, header)
	return ws, err
}

// ErrServerVersion is returned when the server's major.minor version isn't
// the knot command's.
var ErrServerVersion = errors.New("the knot command and server versions don't match")

// checkServerVersion refuses a reply from a server on another major.minor
// version, or one too old to say (before 0.41). A reply without the
// version that isn't from knot, such as a proxy's 502, passes, so its own
// error shows.
func checkServerVersion(resp *http.Response) error {
	version := resp.Header.Get(build.VersionHeader)
	switch {
	case version == "" && resp.StatusCode >= http.StatusInternalServerError:
		return nil
	case version == "":
		return fmt.Errorf("%w: the server is older than knot 0.41, and this knot command is %s; use a knot command matching the server's version", ErrServerVersion, build.Version)
	case !build.SameMajorMinor(version, build.Version):
		return fmt.Errorf("%w: the server is knot %s, and this knot command is %s; use a knot command from version %s", ErrServerVersion, version, build.Version, build.MajorMinor(version))
	}
	return nil
}
