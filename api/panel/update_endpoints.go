package panel

import (
	"context"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

func nodeUpdateEndpointURL(apiHost, endpoint string, serverID int, secretKey string) (string, error) {
	base, err := url.Parse(strings.TrimRight(apiHost, "/"))
	if err != nil || base.Scheme == "" || base.Host == "" {
		return "", fmt.Errorf("invalid node api address")
	}
	base.Path = strings.TrimRight(base.Path, "/") + endpoint
	query := base.Query()
	query.Set("server_id", strconv.Itoa(serverID))
	query.Set("secret_key", secretKey)
	base.RawQuery = query.Encode()
	return base.String(), nil
}

func (c *ServerClient) openDownlink(ctx context.Context, path string, stream bool) (io.ReadCloser, error) {
	target, err := nodeUpdateEndpointURL(c.APIHost, path, c.ServerId, c.SecretKey)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, fmt.Errorf("%s: create downlink request failed", path)
	}
	client := *c.Client.GetClient()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	req.Header.Set("Cache-Control", "no-cache")
	if path == nodeDownlinkEventsPath {
		req.Header.Set("X-Node-Alyra-Ingress", "1")
	}
	req.Header.Set("Accept", "application/json")
	if stream {
		client.Timeout = 0
		req.Header.Set("Accept", "text/event-stream")
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, requestError(path, err)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("%s: http status %d", path, resp.StatusCode)
	}
	if stream {
		mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
		if err != nil || mediaType != "text/event-stream" {
			resp.Body.Close()
			return nil, fmt.Errorf("%s: invalid sse content type", path)
		}
	}
	return resp.Body, nil
}
