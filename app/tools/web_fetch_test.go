package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestWebFetchToolExtractsHTMLText(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprint(w, `<!doctype html><html><head><title>A &amp; title</title><script>head secret</script></head>
		<body><h1>Readable <b>page</b></h1><p>Text &amp; more.</p><script>body secret</script><style>hidden style</style></body></html>`)
	}))
	defer server.Close()

	result := (WebFetchTool{httpClient: server.Client()}).Run(
		context.Background(), json.RawMessage(`{"url":"`+server.URL+`/article"}`),
	)
	if result.Err != nil {
		t.Fatalf("web_fetch: %v", result.Err)
	}
	for _, want := range []string{"Title: A & title", "Readable page", "Text & more."} {
		if !strings.Contains(result.Output, want) {
			t.Errorf("output %q does not contain %q", result.Output, want)
		}
	}
	for _, unwanted := range []string{"head secret", "body secret", "hidden style"} {
		if strings.Contains(result.Output, unwanted) {
			t.Errorf("output contains hidden content %q: %s", unwanted, result.Output)
		}
	}
}

func TestWebFetchToolSupportsTextAndJSONAndCapsOutput(t *testing.T) {
	tests := []struct {
		name        string
		contentType string
		body        string
	}{
		{name: "plain text", contentType: "text/plain", body: "plain body"},
		{name: "json", contentType: "application/json", body: `{"ok":true}`},
		{name: "truncated text", contentType: "text/plain", body: strings.Repeat("界", maxWebTextRunes+1)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", tt.contentType)
				_, _ = fmt.Fprint(w, tt.body)
			}))
			defer server.Close()

			result := (WebFetchTool{httpClient: server.Client()}).Run(
				context.Background(), json.RawMessage(`{"url":"`+server.URL+`"}`),
			)
			if result.Err != nil {
				t.Fatalf("web_fetch: %v", result.Err)
			}
			if tt.name == "truncated text" {
				if !strings.Contains(result.Output, "[content truncated at 20000 characters]") {
					t.Fatalf("output was not marked as truncated")
				}
				return
			}
			if result.Output != tt.body {
				t.Fatalf("output = %q, want %q", result.Output, tt.body)
			}
		})
	}
}

func TestWebFetchToolRejectsInvalidURLsStatusesAndBinaryContent(t *testing.T) {
	if result := (WebFetchTool{}).Run(context.Background(), json.RawMessage(`{"url":"file:///tmp/secret"}`)); result.Err == nil {
		t.Fatal("expected non-HTTP URL to fail")
	}
	if result := (WebFetchTool{}).Run(context.Background(), json.RawMessage(`{"url":"http://user:pass@example.com/"}`)); result.Err == nil {
		t.Fatal("expected embedded credentials to fail")
	}

	for _, tt := range []struct {
		name        string
		status      int
		contentType string
		wantError   string
	}{
		{name: "not found", status: http.StatusNotFound, contentType: "text/html", wantError: "404"},
		{name: "pdf", status: http.StatusOK, contentType: "application/pdf", wantError: "unsupported content type"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", tt.contentType)
				w.WriteHeader(tt.status)
				_, _ = fmt.Fprint(w, "body")
			}))
			defer server.Close()

			result := (WebFetchTool{httpClient: server.Client()}).Run(
				context.Background(), json.RawMessage(`{"url":"`+server.URL+`"}`),
			)
			if result.Err == nil || !strings.Contains(result.Err.Error(), tt.wantError) {
				t.Fatalf("error = %v, want it to contain %q", result.Err, tt.wantError)
			}
		})
	}
}

func TestWebFetchToolRespectsTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer server.Close()

	result := (WebFetchTool{httpClient: &http.Client{Timeout: 20 * time.Millisecond}}).Run(
		context.Background(), json.RawMessage(`{"url":"`+server.URL+`"}`),
	)
	if result.Err == nil || !strings.Contains(result.Err.Error(), "deadline exceeded") {
		t.Fatalf("error = %v, want request timeout", result.Err)
	}
}

func TestWebFetchBlocksPrivateLoopbackAndMetadataAddresses(t *testing.T) {
	blocked := []string{
		"127.0.0.1",
		"10.0.0.1",
		"172.16.0.1",
		"192.168.1.10",
		"169.254.169.254",
		"100.64.0.1",
		"0.0.0.0",
		"::1",
		"::ffff:127.0.0.1",
		"fc00::1",
		"fe80::1",
	}
	for _, raw := range blocked {
		if !isBlockedWebIP(netip.MustParseAddr(raw)) {
			t.Errorf("isBlockedWebIP(%q) = false, want true", raw)
		}
	}
	allowed := []string{"1.1.1.1", "8.8.8.8", "2606:4700:4700::1111"}
	for _, raw := range allowed {
		if isBlockedWebIP(netip.MustParseAddr(raw)) {
			t.Errorf("isBlockedWebIP(%q) = true, want false", raw)
		}
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("default safe WebFetchTool reached loopback test server")
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	for _, url := range []string{
		server.URL,
		"http://localhost/secret",
		"http://169.254.169.254/latest/meta-data/",
	} {
		result := (WebFetchTool{}).Run(context.Background(), json.RawMessage(`{"url":`+quoteJSON(url)+`}`))
		if result.Err == nil {
			t.Fatalf("WebFetchTool allowed restricted URL %q", url)
		}
	}
}

func TestSafeWebClientBlocksUnsafeRedirects(t *testing.T) {
	safeClient := newSafeWebHTTPClient()
	for _, target := range []string{
		"http://127.0.0.1/secret",
		"http://localhost/secret",
		"file:///etc/passwd",
	} {
		req, err := http.NewRequest(http.MethodGet, target, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := safeClient.CheckRedirect(req, []*http.Request{req}); err == nil {
			t.Errorf("CheckRedirect allowed target %q", target)
		}
	}
}

func TestSafeWebClientIgnoresEnvironmentProxy(t *testing.T) {
	proxyHit := false
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		proxyHit = true
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, "proxied secret")
	}))
	defer proxy.Close()

	t.Setenv("HTTP_PROXY", proxy.URL)
	t.Setenv("HTTPS_PROXY", proxy.URL)
	t.Setenv("http_proxy", proxy.URL)
	t.Setenv("https_proxy", proxy.URL)

	client := newSafeWebHTTPClient()
	for _, target := range []string{
		"http://127.0.0.1:1/secret",
		"http://1.1.1.1:1/direct",
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		cancel()
		if resp != nil {
			_ = resp.Body.Close()
		}
		if err == nil {
			t.Fatalf("expected request to %q to fail without using proxy", target)
		}
	}
	res := (WebFetchTool{}).Run(context.Background(), json.RawMessage(`{"url":"http://127.0.0.1:1/secret"}`))
	if res.Err == nil {
		t.Fatal("WebFetchTool unexpectedly succeeded")
	}
	if proxyHit {
		t.Fatal("safe web client contacted environment HTTP proxy")
	}
}

func TestWebFetchExtractsStructuredMarkdownAndXML(t *testing.T) {
	t.Run("markdown html", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = fmt.Fprint(w, `<!doctype html><html><head><title>API Guide</title></head><body>
				<nav><a href="/nav">Skip Nav</a></nav>
				<main>
					<h1>Overview</h1>
					<p>Read the <a href="/docs/start">Getting Started</a> guide and use <code>lune</code>.</p>
					<ul><li>First item</li><li>Second item</li></ul>
					<pre>func main() {
    println("hi")
}</pre>
					<table><tr><th>Key</th><th>Val</th></tr><tr><td>A</td><td>1</td></tr></table>
				</main>
				<footer>Copyright 2026</footer>
			</body></html>`)
		}))
		defer server.Close()

		result := (WebFetchTool{httpClient: server.Client()}).Run(
			context.Background(), json.RawMessage(`{"url":"`+server.URL+`/v1/intro"}`),
		)
		if result.Err != nil {
			t.Fatalf("web_fetch: %v", result.Err)
		}
		for _, want := range []string{
			"Title: API Guide",
			"# Overview",
			"[Getting Started](" + server.URL + "/docs/start)",
			"`lune`",
			"- First item",
			"- Second item",
			"```\nfunc main() {\n    println(\"hi\")\n}\n```",
			"| Key | Val |",
			"| A | 1 |",
		} {
			if !strings.Contains(result.Output, want) {
				t.Errorf("output missing %q:\n%s", want, result.Output)
			}
		}
		for _, unwanted := range []string{"Skip Nav", "Copyright 2026"} {
			if strings.Contains(result.Output, unwanted) {
				t.Errorf("output unexpectedly contains boilerplate %q:\n%s", unwanted, result.Output)
			}
		}
	})

	t.Run("xml feeds", func(t *testing.T) {
		for _, mediaType := range []string{"application/xml", "application/rss+xml"} {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", mediaType)
				_, _ = fmt.Fprint(w, `<rss><channel><title>Feed</title></channel></rss>`)
			}))
			result := (WebFetchTool{httpClient: server.Client()}).Run(
				context.Background(), json.RawMessage(`{"url":"`+server.URL+`"}`),
			)
			server.Close()
			if result.Err != nil || !strings.Contains(result.Output, "<title>Feed</title>") {
				t.Fatalf("mediaType=%s err=%v output=%q", mediaType, result.Err, result.Output)
			}
		}
	})
}
