package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// devFile holds the credentials `sinuelo dev` creates for local work. The
// CLI and the Python SDK find it by walking up from the current directory.
const devFile = ".sinuelo/dev.json"

type devCreds struct {
	URL      string `json:"url"`
	APIKey   string `json:"api_key"`
	TenantID string `json:"tenant_id"`
}

func findDevCreds() (devCreds, string, bool) {
	dir, _ := os.Getwd()
	for {
		p := filepath.Join(dir, devFile)
		if raw, err := os.ReadFile(p); err == nil {
			var c devCreds
			if json.Unmarshal(raw, &c) == nil && c.APIKey != "" {
				return c, p, true
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return devCreds{}, "", false
		}
		dir = parent
	}
}

func writeDevCreds(c devCreds) (string, error) {
	if err := os.MkdirAll(filepath.Dir(devFile), 0o700); err != nil {
		return "", err
	}
	// Keep the key out of git even if the project's .gitignore misses it.
	_ = os.WriteFile(filepath.Join(filepath.Dir(devFile), ".gitignore"), []byte("*\n"), 0o600)
	raw, _ := json.MarshalIndent(c, "", "  ")
	if err := os.WriteFile(devFile, append(raw, '\n'), 0o600); err != nil {
		return "", err
	}
	abs, _ := filepath.Abs(devFile)
	return abs, nil
}

// client talks to the Sinuelo API for the operator commands.
type client struct {
	base, key, source string
	http              *http.Client
}

// newClient resolves where to connect and with which key:
// --url/--api-key flags, then SINUELO_URL/SINUELO_API_KEY, then .sinuelo/dev.json.
func newClient(urlFlag, keyFlag string) (*client, error) {
	c := &client{base: urlFlag, key: keyFlag, http: &http.Client{Timeout: 30 * time.Second}}
	if c.key != "" {
		c.source = "--api-key"
	}
	if c.key == "" {
		if c.key = os.Getenv("SINUELO_API_KEY"); c.key != "" {
			c.source = "SINUELO_API_KEY"
		}
	}
	dev, path, haveDev := findDevCreds()
	if c.key == "" && haveDev {
		c.key, c.source = dev.APIKey, path
	}
	if c.base == "" {
		c.base = os.Getenv("SINUELO_URL")
	}
	if c.base == "" && haveDev {
		c.base = dev.URL
	}
	if c.base == "" {
		c.base = "http://localhost:8090"
	}
	c.base = strings.TrimRight(c.base, "/")
	if c.key == "" {
		return nil, userError{
			msg: "no API key found",
			hints: []string{
				"for local work, start `sinuelo dev`: it creates a key and saves it in " + devFile,
				"or set SINUELO_API_KEY (create one with `sinuelo tenant create --name NAME`)",
			}}
	}
	return c, nil
}

// apiError is an error the API answered with.
type apiError struct {
	Status        int
	Code, Message string
}

func (e *apiError) Error() string { return fmt.Sprintf("%s (%d %s)", e.Message, e.Status, e.Code) }

func (c *client) do(ctx context.Context, method, path string, body, out any) error {
	var rdr io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rdr)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "sinuelo-cli/"+version)
	res, err := c.http.Do(req)
	if err != nil {
		return c.connError(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	if res.StatusCode >= 400 {
		var e struct {
			Error struct{ Code, Message string } `json:"error"`
		}
		_ = json.Unmarshal(raw, &e)
		ae := &apiError{Status: res.StatusCode, Code: e.Error.Code, Message: e.Error.Message}
		if res.StatusCode == 401 {
			return userError{msg: "the API key was rejected", hints: []string{
				"key taken from " + c.source,
				"if the database was reset, restart `sinuelo dev` to get a new dev key",
			}}
		}
		if ae.Message == "" {
			ae.Message = strings.TrimSpace(string(raw))
		}
		return ae
	}
	if out != nil && len(raw) > 0 {
		return json.Unmarshal(raw, out)
	}
	return nil
}

func (c *client) connError(err error) error {
	var op *net.OpError
	var ue *url.Error
	if errors.As(err, &op) && op.Op == "dial" || errors.As(err, &ue) && strings.Contains(ue.Error(), "refused") {
		return userError{msg: "can't reach Sinuelo at " + c.base, hints: []string{
			"is it running? start it with `sinuelo dev` (or `sinuelo server`)",
			"or point the CLI elsewhere with --url / SINUELO_URL",
		}}
	}
	return err
}

// userError is a failure the user can fix; main prints it with its hints
// and no stack of wrapped errors.
type userError struct {
	msg   string
	hints []string
}

func (e userError) Error() string { return e.msg }
