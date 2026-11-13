package ixlabs

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestRetryDelay(t *testing.T) {
	now := time.Unix(1800000000, 0).UTC()
	for _, test := range []struct {
		value, reset string
		want         time.Duration
	}{{"30", "", 30 * time.Second}, {"0", "", time.Second}, {"999999999999999", "", 24 * time.Hour}, {now.Add(2 * time.Minute).Format(http.TimeFormat), "", 2 * time.Minute}, {"invalid", "1800000045", 45 * time.Second}, {"-1", "", 0}, {"invalid", "", 0}} {
		if got := retryDelay(http.Header{"Retry-After": {test.value}, "Ratelimit-Reset": {test.reset}}, now); got != test.want {
			t.Fatalf("%q got %v want %v", test.value, got, test.want)
		}
	}
}

func TestCredentialsNeverFollowRedirect(t *testing.T) {
	called := false
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
	defer target.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer origin.Close()
	request, err := http.NewRequest(http.MethodPost, origin.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer secret")
	response, err := newHTTPClient(time.Second).Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if called || response.StatusCode != http.StatusTemporaryRedirect {
		t.Fatal("credential-bearing redirect was followed")
	}
}

func TestReadBodyLimitAndSSEValidation(t *testing.T) {
	response := &http.Response{Body: io.NopCloser(strings.NewReader("12345"))}
	if _, err := readBody(response, 4); err == nil {
		t.Fatal("oversized response accepted")
	}
	for _, body := range []string{"data: not-json\n\n", "data: {\"id\":2}\n\n", "data: {\"id\":1}\n\ndata: {\"id\":1}\n\n"} {
		if _, err := sseResponse([]byte(body), 1); err == nil {
			t.Fatal("invalid SSE accepted")
		}
	}
}
