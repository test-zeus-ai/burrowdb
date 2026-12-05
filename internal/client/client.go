// Package client talks to a burrowDB (PocketBase-compatible) server over its REST API.
package client

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Client is a REST client for one server.
type Client struct {
	BaseURL string
	Token   string
	HTTP    *http.Client
}

// APIError is a non-2xx answer from the server.
type APIError struct {
	Status  int            `json:"status"`
	Message string         `json:"message"`
	Data    map[string]any `json:"data,omitempty"`
}

func (e *APIError) Error() string {
	msg := e.Message
	if len(e.Data) > 0 {
		b, _ := json.Marshal(e.Data)
		msg += " " + string(b)
	}
	return fmt.Sprintf("server answered %d: %s", e.Status, msg)
}

// New builds a client; token may be empty.
func New(baseURL, token string) *Client {
	return &Client{
		BaseURL: strings.TrimRight(baseURL, "/"),
		Token:   token,
		HTTP:    &http.Client{Timeout: 60 * time.Second},
	}
}

// Do sends a JSON request and decodes a JSON answer into out (when out is not nil).
func (c *Client) Do(ctx context.Context, method, path string, query url.Values, body any, out any) error {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := c.newRequest(ctx, method, path, query, rdr)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return c.send(req, out)
}

// PathError is returned for a request path with a dot segment ("." or "..") or an encoded
// slash in a segment: a name such as ".." would otherwise address another endpoint.
type PathError struct{ Path string }

func (e *PathError) Error() string {
	return fmt.Sprintf("invalid name in request path %q: names cannot be \".\", \"..\" or contain \"/\"", e.Path)
}

// CheckPath rejects paths with dot segments or encoded slashes.
func CheckPath(path string) error {
	for _, seg := range strings.Split(path, "/") {
		low := strings.ToLower(seg)
		if seg == "." || seg == ".." || low == "%2e" || low == "%2e%2e" || low == ".%2e" || low == "%2e." || strings.Contains(low, "%2f") {
			return &PathError{Path: path}
		}
	}
	return nil
}

// ErrStreamClosed is returned by Subscribe when the server ends the realtime stream.
var ErrStreamClosed = errors.New("the server closed the realtime stream")

func (c *Client) newRequest(ctx context.Context, method, path string, query url.Values, body io.Reader) (*http.Request, error) {
	if err := CheckPath(path); err != nil {
		return nil, err
	}
	u := c.BaseURL + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	if c.Token != "" {
		req.Header.Set("Authorization", c.Token)
	}
	req.Header.Set("Accept", "application/json")
	return req, nil
}

func (c *Client) send(req *http.Request, out any) error {
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		apiErr := &APIError{Status: resp.StatusCode}
		if json.Unmarshal(raw, apiErr) != nil || apiErr.Message == "" {
			apiErr.Message = strings.TrimSpace(string(raw))
		}
		apiErr.Status = resp.StatusCode
		return apiErr
	}
	if out == nil || len(raw) == 0 || resp.StatusCode == http.StatusNoContent {
		return nil
	}
	if p, ok := out.(*json.RawMessage); ok {
		*p = append((*p)[:0], raw...)
		return nil
	}
	return json.Unmarshal(raw, out)
}

// AuthWithPassword signs in to an auth collection (_superusers for a superuser) and stores the token.
func (c *Client) AuthWithPassword(ctx context.Context, collection, identity, password string) (map[string]any, error) {
	var out struct {
		Token  string         `json:"token"`
		Record map[string]any `json:"record"`
	}
	err := c.Do(ctx, http.MethodPost, "/api/collections/"+url.PathEscape(collection)+"/auth-with-password", nil,
		map[string]any{"identity": identity, "password": password}, &out)
	if err != nil {
		return nil, err
	}
	c.Token = out.Token
	return out.Record, nil
}

// UploadRecord creates (id == "") or updates a record with multipart fields and files.
func (c *Client) UploadRecord(ctx context.Context, collection, id string, fields map[string]string, files map[string]string) (json.RawMessage, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for k, v := range fields {
		if err := mw.WriteField(k, v); err != nil {
			return nil, err
		}
	}
	for field, path := range files {
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		w, err := mw.CreateFormFile(field, filepath.Base(path))
		if err == nil {
			_, err = io.Copy(w, f)
		}
		f.Close()
		if err != nil {
			return nil, err
		}
	}
	if err := mw.Close(); err != nil {
		return nil, err
	}
	method, path := http.MethodPost, "/api/collections/"+url.PathEscape(collection)+"/records"
	if id != "" {
		method, path = http.MethodPatch, path+"/"+url.PathEscape(id)
	}
	req, err := c.newRequest(ctx, method, path, nil, &buf)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	var out json.RawMessage
	return out, c.send(req, &out)
}

// Download writes the body of a GET to w.
func (c *Client) Download(ctx context.Context, path string, query url.Values, w io.Writer) error {
	req, err := c.newRequest(ctx, http.MethodGet, path, query, nil)
	if err != nil {
		return err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(resp.Body)
		return &APIError{Status: resp.StatusCode, Message: strings.TrimSpace(string(raw))}
	}
	_, err = io.Copy(w, resp.Body)
	return err
}

// Event is one realtime message.
type Event struct {
	Name string          `json:"name"`
	Data json.RawMessage `json:"data"`
}

// Subscribe opens the realtime stream, subscribes to topics and calls fn for every event until ctx ends.
// onConnect runs after every (re)subscribe, which is when a client should refetch what it shows.
// It returns nil when ctx ends and ErrStreamClosed when the server closes the stream; callers
// that want to keep watching reconnect (and refetch) on ErrStreamClosed or a network error.
func (c *Client) Subscribe(ctx context.Context, topics []string, onConnect func(), fn func(Event)) error {
	req, err := c.newRequest(ctx, http.MethodGet, "/api/realtime", nil, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")
	httpc := &http.Client{} // no timeout on a stream
	resp, err := httpc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return &APIError{Status: resp.StatusCode, Message: "realtime connect failed"}
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64*1024), 8*1024*1024)
	var name string
	var data strings.Builder
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "event:"):
			name = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			data.WriteString(strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		case line == "":
			if name == "" && data.Len() == 0 {
				continue
			}
			ev := Event{Name: name, Data: json.RawMessage(data.String())}
			name = ""
			data.Reset()
			if ev.Name == "PB_CONNECT" {
				var conn struct {
					ClientID string `json:"clientId"`
				}
				if err := json.Unmarshal(ev.Data, &conn); err != nil {
					return fmt.Errorf("bad PB_CONNECT: %w", err)
				}
				if err := c.Do(ctx, http.MethodPost, "/api/realtime", nil,
					map[string]any{"clientId": conn.ClientID, "subscriptions": topics}, nil); err != nil {
					return fmt.Errorf("subscribe: %w", err)
				}
				if onConnect != nil {
					onConnect()
				}
				continue
			}
			fn(ev)
		}
	}
	if ctx.Err() != nil {
		return nil
	}
	if err := sc.Err(); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return ErrStreamClosed
}
