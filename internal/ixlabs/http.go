package ixlabs

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

func decodeStrict(data []byte, target any) error {
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return errors.New("null configuration")
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(target); err != nil {
		return err
	}
	if err := d.Decode(new(any)); !errors.Is(err, io.EOF) {
		return errors.New("expected one JSON object")
	}
	return nil
}

func newHTTPClient(timeout time.Duration) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = timeout
	transport.MaxIdleConnsPerHost = 4
	return &http.Client{Transport: transport, Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func readBody(response *http.Response, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return nil, errors.New("could not read HTTP response")
	}
	if int64(len(data)) > limit {
		return nil, errors.New("HTTP response exceeds size limit")
	}
	return data, nil
}

func retryDelay(header http.Header, now time.Time) time.Duration {
	if value := strings.TrimSpace(header.Get("Retry-After")); value != "" {
		if seconds, err := strconv.ParseInt(value, 10, 64); err == nil && seconds >= 0 {
			return max(time.Second, time.Duration(min(seconds, 86400))*time.Second)
		}
		if at, err := http.ParseTime(value); err == nil {
			return min(24*time.Hour, max(time.Second, at.Sub(now)))
		}
	}
	if epoch, err := strconv.ParseInt(header.Get("RateLimit-Reset"), 10, 64); err == nil && epoch > 0 {
		return min(24*time.Hour, max(time.Second, time.Unix(epoch, 0).Sub(now)))
	}
	return 0
}
