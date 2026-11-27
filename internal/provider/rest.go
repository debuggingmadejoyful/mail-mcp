package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const maxResponseBytes = 64 << 20

type REST struct {
	Client  *http.Client
	Base    string
	Name    string
	Headers map[string]string
}

type APIError struct {
	Provider string
	Status   int
	Code     string
	Message  string
}

func (e *APIError) Error() string {
	detail := strings.TrimSpace(e.Code + " " + e.Message)
	if detail == "" {
		detail = http.StatusText(e.Status)
	}
	return fmt.Sprintf("%s answered %d: %s", e.Provider, e.Status, detail)
}

func (r REST) url(path string, query url.Values) string {
	target := path
	if !strings.HasPrefix(path, "https://") && !strings.HasPrefix(path, "http://") {
		target = strings.TrimRight(r.Base, "/") + path
	}
	if len(query) > 0 {
		separator := "?"
		if strings.Contains(target, "?") {
			separator = "&"
		}
		target += separator + strings.ReplaceAll(query.Encode(), "+", "%20")
	}
	return target
}

func (r REST) Do(ctx context.Context, method, path string, query url.Values, in, out any) error {
	var payload []byte
	if in != nil {
		encoded, err := json.Marshal(in)
		if err != nil {
			return err
		}
		payload = encoded
	}
	for attempt := 0; ; attempt++ {
		wait, err := r.once(ctx, method, r.url(path, query), payload, out)
		if wait <= 0 || attempt >= 2 {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
}

func (r REST) once(ctx context.Context, method, target string, payload []byte, out any) (time.Duration, error) {
	var body io.Reader
	if payload != nil {
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return 0, err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	for k, v := range r.Headers {
		req.Header.Set(k, v)
	}
	resp, err := r.Client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return 0, err
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if out == nil || len(raw) == 0 {
			return 0, nil
		}
		return 0, json.Unmarshal(raw, out)
	}
	apiErr := &APIError{Provider: r.Name, Status: resp.StatusCode}
	var envelope struct {
		Error struct {
			Code    json.RawMessage `json:"code"`
			Status  string          `json:"status"`
			Message string          `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &envelope) == nil {
		apiErr.Message = envelope.Error.Message
		apiErr.Code = envelope.Error.Status
		var code string
		if json.Unmarshal(envelope.Error.Code, &code) == nil {
			apiErr.Code = code
		}
	}
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable {
		return retryDelay(resp.Header.Get("Retry-After")), apiErr
	}
	return 0, apiErr
}

func retryDelay(header string) time.Duration {
	seconds, err := strconv.Atoi(strings.TrimSpace(header))
	if err != nil || seconds < 1 {
		return time.Second
	}
	if seconds > 5 {
		return 0
	}
	return time.Duration(seconds) * time.Second
}
