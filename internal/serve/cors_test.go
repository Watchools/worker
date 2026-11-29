package serve

import (
	"net/http"
	"slices"
	"strings"
	"testing"
)

const webOrigin = "https://watchools.com"

func assertAllowed(t *testing.T, resp *http.Response, origin string) {
	t.Helper()

	if got := resp.Header.Get("Access-Control-Allow-Origin"); got != origin {
		t.Fatalf("Access-Control-Allow-Origin = %q on %d, want %q", got, resp.StatusCode, origin)
	}

	exposed := headerList(resp.Header.Get("Access-Control-Expose-Headers"))
	for _, name := range []string{
		"Content-Length",
		"Content-Range",
		"Accept-Ranges",
	} {
		if !slices.Contains(exposed, name) {
			t.Fatalf("Access-Control-Expose-Headers = %v, want %s", exposed, name)
		}
	}

	if !slices.Contains(resp.Header.Values("Vary"), "Origin") {
		t.Fatalf("Vary = %v, want Origin", resp.Header.Values("Vary"))
	}
}

func assertNotAllowed(t *testing.T, resp *http.Response) {
	t.Helper()

	for name := range resp.Header {
		if strings.HasPrefix(name, "Access-Control-") {
			t.Fatalf("%s = %q on %d for an origin that is not allowed", name, resp.Header.Get(name), resp.StatusCode)
		}
	}
}

func headerList(value string) []string {
	var names []string

	for name := range strings.SplitSeq(value, ",") {
		names = append(names, strings.TrimSpace(name))
	}

	return names
}

func TestAWebOriginFromThePollIsAllowed(t *testing.T) {
	h := newHarness(t)
	h.setWebOrigins(webOrigin)

	resp := h.do(http.MethodGet, h.http.URL+"/v1/ping", map[string]string{"Origin": webOrigin})
	assertStatus(t, resp, http.StatusOK)
	assertAllowed(t, resp, webOrigin)
}

func TestTheEnvOriginIsAllowedWithAnEmptyPollList(t *testing.T) {
	h := newHarness(t)

	resp := h.do(http.MethodGet, h.http.URL+"/v1/ping", map[string]string{"Origin": envOrigin})
	assertAllowed(t, resp, envOrigin)

	other := h.do(http.MethodGet, h.http.URL+"/v1/ping", map[string]string{"Origin": webOrigin})
	assertNotAllowed(t, other)
}

func TestTheOriginListFollowsThePoll(t *testing.T) {
	h := newHarness(t)
	h.setWebOrigins("https://Watchools.com/")

	assertAllowed(t, h.do(http.MethodGet, h.http.URL+"/v1/ping", map[string]string{"Origin": webOrigin}), webOrigin)

	h.setWebOrigins("https://staging.watchools.com")

	assertNotAllowed(t, h.do(http.MethodGet, h.http.URL+"/v1/ping", map[string]string{"Origin": webOrigin}))
}

func TestAnOriginThatIsNotAllowedGetsNoCORSHeaders(t *testing.T) {
	h := newHarness(t)
	h.setWebOrigins(webOrigin)

	for _, origin := range []string{
		"https://evil.example",
		"https://watchools.com.evil.example",
		"http://watchools.com",
		"null",
	} {
		resp := h.do(http.MethodGet, h.http.URL+"/v1/ping", map[string]string{"Origin": origin})
		assertStatus(t, resp, http.StatusOK)
		assertNotAllowed(t, resp)
	}

	assertNotAllowed(t, h.do(http.MethodGet, h.http.URL+"/v1/ping", nil))
}

func TestCORSCoversPartialAndErrorAnswers(t *testing.T) {
	h := newHarness(t)
	h.setWebOrigins(webOrigin)
	session := h.openSession(movieRel)

	partial := h.do(http.MethodGet, session.SessionURL, map[string]string{"Origin": webOrigin, "Range": "bytes=0-9"})
	assertStatus(t, partial, http.StatusPartialContent)
	assertAllowed(t, partial, webOrigin)

	unsatisfiable := h.do(http.MethodGet, session.SessionURL, map[string]string{
		"Origin": webOrigin,
		"Range":  "bytes=999999-",
	})
	assertStatus(t, unsatisfiable, http.StatusRequestedRangeNotSatisfiable)
	assertAllowed(t, unsatisfiable, webOrigin)

	missing := h.do(http.MethodGet, h.http.URL+"/v1/s/unknown/stream", map[string]string{"Origin": webOrigin})
	assertStatus(t, missing, http.StatusNotFound)
	assertAllowed(t, missing, webOrigin)

	unrouted := h.do(http.MethodGet, h.http.URL+"/nowhere", map[string]string{"Origin": webOrigin})
	assertStatus(t, unrouted, http.StatusNotFound)
	assertAllowed(t, unrouted, webOrigin)
}

func TestAPreflightFromAnAllowedOriginIsAnswered(t *testing.T) {
	h := newHarness(t)
	h.setWebOrigins(webOrigin)
	session := h.openSession(movieRel)

	resp := h.do(http.MethodOptions, session.SessionURL, map[string]string{
		"Origin":                         webOrigin,
		"Access-Control-Request-Method":  http.MethodGet,
		"Access-Control-Request-Headers": "range",
	})
	assertStatus(t, resp, http.StatusNoContent)
	assertAllowed(t, resp, webOrigin)

	if headers := headerList(resp.Header.Get("Access-Control-Allow-Headers")); !slices.Contains(headers, "Range") ||
		!slices.Contains(headers, "Content-Type") {
		t.Fatalf("Access-Control-Allow-Headers = %v, want Range and Content-Type", headers)
	}

	methods := headerList(resp.Header.Get("Access-Control-Allow-Methods"))
	for _, method := range []string{
		http.MethodGet,
		http.MethodHead,
		http.MethodPost,
		http.MethodDelete,
	} {
		if !slices.Contains(methods, method) {
			t.Fatalf("Access-Control-Allow-Methods = %v, want %s", methods, method)
		}
	}
}

func TestAPreflightFromAnotherOriginGetsNoCORSHeaders(t *testing.T) {
	h := newHarness(t)
	h.setWebOrigins(webOrigin)

	resp := h.do(http.MethodOptions, h.http.URL+"/v1/relay/sessions", map[string]string{
		"Origin":                        "https://evil.example",
		"Access-Control-Request-Method": http.MethodPost,
	})
	assertStatus(t, resp, http.StatusNoContent)
	assertNotAllowed(t, resp)
}
