package safehttp

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func TestRedirectCredentials(t *testing.T) {
	c := NewClient(&ClientOptions{AllowedHosts: []string{"example.com"}})
	fixture(t, c, true, func(w http.ResponseWriter, r *http.Request) {
		want := ""
		if r.URL.Path == "/start" || r.URL.Path == "/same" {
			want = "Bearer secret"
		}
		if r.Header.Get("Authorization") != want || r.Referer() != "" || r.Header.Get("Cookie") != "" || r.TLS.ServerName != "example.com" {
			t.Errorf("%s: headers=%v SNI=%s", r.URL, r.Header, r.TLS.ServerName)
		}
		w.Header().Set("Set-Cookie", "secret=x")
		switch r.URL.Path {
		case "/start":
			http.Redirect(w, r, "https://example.com:443/same", http.StatusFound)
		case "/same":
			http.Redirect(w, r, "https://example.com:8443/away", http.StatusFound)
		case "/away":
			http.Redirect(w, r, "https://example.com/back", http.StatusFound)
		case "/back":
			_, _ = fmt.Fprint(w, "done")
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	})
	r := request(t, http.MethodGet, "https://example.com/start", nil)
	r.Header["aUthorization"] = []string{"Bearer secret"}
	resp, err := c.Do(r)
	checkResponse(t, resp, err, 200, "done")
}

func TestRedirectBodies(t *testing.T) {
	c := NewClient(nil)
	fixture(t, c, false, func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		switch r.URL.Path {
		case "/dir/drop", "/dir/stream":
			if r.Method != http.MethodPost || string(b) != "data" {
				t.Errorf("initial request: %s %q", r.Method, b)
			}
			next := "drop/next"
			if r.URL.Path == "/dir/stream" {
				next = "stream/next"
			}
			http.Redirect(w, r, next, http.StatusSeeOther)
		case "/dir/drop/next", "/dir/stream/next":
			if r.Method != http.MethodGet || len(b) != 0 || r.Header.Get("Content-Type") != "" {
				t.Errorf("unexpected representation %s %q %v", r.Method, b, r.Header)
			}
			if r.URL.Path == "/dir/drop/next" {
				w.Header().Set("Location", "../../end")
			}
			w.WriteHeader(http.StatusTemporaryRedirect)
			_, _ = fmt.Fprint(w, "stopped")
		case "/keep":
			w.Header().Set("Location", "/end")
			w.WriteHeader(http.StatusPermanentRedirect)
			_, _ = fmt.Fprint(w, "unfollowed")
		case "/cross":
			http.Redirect(w, r, "http://other.test/end", http.StatusTemporaryRedirect)
		case "/end":
			switch {
			case r.Method == http.MethodGet && len(b) == 0 && r.Header.Get("Content-Type") == "":
				_, _ = fmt.Fprint(w, "dropped")
			case r.Method == http.MethodPost && string(b) == "data" && r.Header.Get("Content-Type") == "text/plain":
				_, _ = fmt.Fprint(w, "replayed")
			default:
				t.Errorf("unexpected final request: %s %q %v", r.Method, b, r.Header)
			}
		default:
			t.Error(r.URL)
		}
	})
	replayErr := errors.New("cannot reopen")
	for _, tc := range []struct {
		path         string
		stream, fail bool
		status       int
		body         string
		want         error
	}{
		{"dir/drop", false, false, 200, "dropped", nil},
		// Go checks the initial POST's replay eligibility even after the 303 produced a GET.
		{"dir/stream", true, false, http.StatusTemporaryRedirect, "stopped", nil},
		{"keep", false, false, 200, "replayed", nil},
		{"keep", true, false, 308, "unfollowed", nil},
		{"keep", false, true, 0, "", replayErr},
		{"cross", false, false, 0, "", ErrBlocked},
	} {
		var body io.Reader = strings.NewReader("data")
		if tc.stream {
			body = io.NopCloser(body)
		}
		r := request(t, http.MethodPost, "http://example.com/"+tc.path, body)
		r.Header.Set("Content-Type", "text/plain")
		if tc.fail {
			r.GetBody = func() (io.ReadCloser, error) { return nil, replayErr }
		}
		resp, err := c.Do(r)
		if tc.want == nil {
			checkResponse(t, resp, err, tc.status, tc.body)
		} else if !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", tc.path, err, tc.want)
		}
	}
}

func TestRedirectPolicy(t *testing.T) {
	for _, tc := range []struct {
		name      string
		locations []string
		disabled  bool
		want      error
	}{
		{"missing", nil, false, ErrInvalidRedirect},
		{"duplicate", []string{"/one", "/two"}, false, ErrInvalidRedirect},
		{"malformed", []string{"/bad%"}, false, ErrInvalidRedirect},
		{"private", []string{"https://127.0.0.1/"}, false, ErrBlocked},
		{"downgrade", []string{"http://example.com/"}, false, ErrBlocked},
		{"disabled", []string{"https://127.0.0.1/"}, true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := NewClient(&ClientOptions{DisableRedirects: tc.disabled, MaxRedirects: 1})
			dials := fixture(t, c, true, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/start" {
					t.Error("unexpected redirect request")
				}
				for _, loc := range tc.locations {
					w.Header().Add("Location", loc)
				}
				w.WriteHeader(http.StatusMovedPermanently)
				_, _ = fmt.Fprint(w, "first")
			})
			resp, err := c.Do(request(t, http.MethodGet, "https://example.com/start", nil))
			if tc.disabled {
				checkResponse(t, resp, err, 301, "first")
			} else if !errors.Is(err, tc.want) {
				t.Errorf("got %v, want %v", err, tc.want)
			}
			if dials.Load() != 1 {
				t.Errorf("dials=%d", dials.Load())
			}
		})
	}
}

func TestOneRedirect(t *testing.T) {
	c := NewClient(&ClientOptions{MaxRedirects: 1})
	var hits atomic.Int32
	fixture(t, c, false, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/start":
			http.Redirect(w, r, "/second", http.StatusFound)
		case "/second":
			http.Redirect(w, r, "/third", http.StatusFound)
		default:
			t.Error("followed second redirect")
		}
	})
	resp, err := c.Do(request(t, http.MethodGet, "http://example.com/start", nil))
	if err == nil {
		_ = resp.Body.Close()
	}
	if !errors.Is(err, ErrTooManyRedirects) || hits.Load() != 2 {
		t.Fatalf("%d requests: %v", hits.Load(), err)
	}
}
