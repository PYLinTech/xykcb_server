package httpclient

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestExportAndImportDualPathCookies(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Logon.do":
			http.SetCookie(w, &http.Cookie{Name: "JSESSIONID", Value: "ROOT-SESS", Path: "/"})
			http.SetCookie(w, &http.Cookie{Name: "SERVERID", Value: "125", Path: "/"})
			http.Redirect(w, r, "/jsxsd/framework/xsMain.htmlx", http.StatusFound)
		case "/jsxsd/framework/xsMain.htmlx":
			http.SetCookie(w, &http.Cookie{Name: "JSESSIONID", Value: "JXSXD-SESS", Path: "/jsxsd"})
			_, _ = w.Write([]byte("OK"))
		case "/jsxsd/xskb/xskb_list.do":
			ckHeader := r.Header.Get("Cookie")
			_, _ = w.Write([]byte(ckHeader))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cl1, err := New(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cl1.PostForm(context.Background(), "/Logon.do?method=logon", nil, nil); err != nil {
		t.Fatal(err)
	}
	exported := cl1.ExportCookies()
	if len(exported) != 3 {
		t.Fatalf("expected 3 exported cookies (root JSESSIONID, SERVERID, /jsxsd JSESSIONID), got %+v", exported)
	}

	cl2, err := New(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	cl2.ImportCookies(exported)
	res, err := cl2.Get(context.Background(), "/jsxsd/xskb/xskb_list.do", nil)
	if err != nil {
		t.Fatal(err)
	}
	cookieText := res.Text()
	if cookieText == "" || !containsAll(cookieText, "JSESSIONID=JXSXD-SESS", "SERVERID=125") {
		t.Fatalf("restored client did not send /jsxsd and SERVERID cookies: %q", cookieText)
	}
}

func TestRedirectAndHeaderSemantics(t *testing.T) {
	calls := 0
	var secondMethod, secondAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		switch r.URL.Path {
		case "/loop":
			http.Redirect(w, r, "/loop", http.StatusFound)
		case "/post-302":
			http.Redirect(w, r, "/dest", http.StatusFound)
		case "/dest":
			secondMethod = r.Method
			secondAuth = r.Header.Get("Authorization")
			_, _ = w.Write([]byte("done"))
		}
	}))
	defer srv.Close()

	cl, err := New(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	res, err := cl.PostForm(context.Background(), "/post-302", nil, nil)
	if err != nil || res.Text() != "done" || secondMethod != http.MethodGet || secondAuth != "" {
		t.Fatalf("unexpected 302 redirect behavior: res=%+v err=%v method=%s", res, err, secondMethod)
	}

	calls = 0
	if _, err := cl.Get(context.Background(), "/loop", nil); err == nil {
		t.Fatalf("expected redirect loop error")
	}
	if calls != maxRedirects {
		t.Fatalf("expected %d redirect attempts, got %d", maxRedirects, calls)
	}
}

func TestCrossOriginRedirectBlockedAndRetrySemantics(t *testing.T) {
	externalHit := false
	extSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		externalHit = true
		_, _ = w.Write([]byte("secret"))
	}))
	defer extSrv.Close()

	getAttempts := 0
	postAttempts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ssrf":
			// Redirect to a different hostname (example.com) must be rejected before dialing.
			http.Redirect(w, r, "http://example.invalid/meta", http.StatusFound)
		case "/rate-limit":
			w.WriteHeader(http.StatusTooManyRequests)
		case "/flaky-get":
			getAttempts++
			if getAttempts == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = w.Write([]byte("recovered"))
		case "/flaky-post":
			postAttempts++
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer srv.Close()

	cl, err := New(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cl.Get(context.Background(), "/ssrf", nil); err == nil {
		t.Fatal("expected cross-origin redirect to be rejected")
	}
	// Scheme downgrade or cross-port redirect on same hostname must also be rejected.
	downgradeURL := strings.Replace(srv.URL, "http://", "https://", 1) + "/downgrade"
	if clHTTPS, err := New(strings.Replace(srv.URL, "http://", "https://", 1)); err == nil {
		if _, err := clHTTPS.resolve(downgradeURL); err != nil {
			t.Fatalf("unexpected error for matching origin: %v", err)
		}
		if _, err := clHTTPS.resolve(srv.URL + "/downgrade"); err == nil {
			t.Fatal("expected scheme downgrade to be rejected by resolve")
		}
	}
	if externalHit {
		t.Fatal("external host must not be contacted")
	}
	if _, err := cl.Get(context.Background(), "/rate-limit", nil); err == nil {
		t.Fatal("expected 429 to return error")
	}
	res, err := cl.Get(context.Background(), "/flaky-get", nil)
	if err != nil || res.Text() != "recovered" || getAttempts != 2 {
		t.Fatalf("expected GET 503 retry recovery, got res=%+v err=%v attempts=%d", res, err, getAttempts)
	}
	if _, err := cl.PostForm(context.Background(), "/flaky-post", nil, nil); err == nil || postAttempts != 1 {
		t.Fatalf("expected POST 503 not retried, err=%v attempts=%d", err, postAttempts)
	}
	// Shared transport reuse with isolated jars
	cl2, err := New(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if cl.http.Transport != cl2.http.Transport || cl.jar == cl2.jar {
		t.Fatal("expected shared Transport with isolated per-client CookieJar")
	}
}

func containsAll(s string, subs ...string) bool {
	for _, sub := range subs {
		if !contains(s, sub) {
			return false
		}
	}
	return true
}

func contains(s, sub string) bool {
	return len(sub) == 0 || (len(s) >= len(sub) && indexString(s, sub) >= 0)
}

func indexString(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
