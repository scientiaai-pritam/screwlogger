package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"screwlogger/internal/protocol"
)

// designerClient talks to the server's designer registry with the device token.
// The list is cached in <data_dir>/designers.json so the sign-in popup can fill
// in known names while the server is unreachable.
type designerClient struct {
	serverURL string
	token     string
	cachePath string
	client    *http.Client
}

func newDesignerClient(cfg Config, cachePath string) *designerClient {
	return &designerClient{
		serverURL: strings.TrimRight(cfg.ServerURL, "/"),
		token:     cfg.Token,
		cachePath: cachePath,
		client:    &http.Client{Timeout: 5 * time.Second},
	}
}

// Known returns the server's designer list, falling back to the last cached
// copy when the server cannot be reached.
func (c *designerClient) Known(ctx context.Context) []protocol.Designer {
	var list []protocol.Designer
	if err := c.do(ctx, http.MethodGet, nil, &list); err == nil {
		if b, err := json.Marshal(list); err == nil {
			os.WriteFile(c.cachePath, b, 0o600)
		}
		return list
	}
	if b, err := os.ReadFile(c.cachePath); err == nil {
		json.Unmarshal(b, &list)
	}
	return list
}

// Register records an identification and returns the server's entry for the
// code (whose name wins when the code was already known).
func (c *designerClient) Register(ctx context.Context, d protocol.Designer) (protocol.Designer, error) {
	var out protocol.Designer
	err := c.do(ctx, http.MethodPost, d, &out)
	return out, err
}

func (c *designerClient) do(ctx context.Context, method string, in, out any) error {
	var body *bytes.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	} else {
		body = bytes.NewReader(nil)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.serverURL+"/v1/designers", body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("designers: server answered %s", resp.Status)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
