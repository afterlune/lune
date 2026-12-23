package tools

import (
	"net/url"
	"testing"
)

func FuzzParseHTMLPage(f *testing.F) {
	f.Add([]byte(`<!doctype html><html><head><title>Doc</title></head><body><main><h1>Hi</h1><p><a href="/p">link</a></p><pre>x</pre></main></body></html>`))
	f.Add([]byte(`<nav>skip</nav><article><ul><li>one</li></ul><table><tr><td>a|b</td></tr></table></article>`))
	f.Add([]byte(`<a href="javascript:alert(1)">bad</a><code>inline</code>`))
	baseURL, _ := url.Parse("https://example.com/root/")
	f.Fuzz(func(_ *testing.T, data []byte) {
		if len(data) > 64<<10 {
			return
		}
		_, _, _ = parseHTMLPage(data, baseURL)
	})
}

func FuzzParseDuckDuckGoResults(f *testing.F) {
	f.Add([]byte(`<table><tr><td><a class="result-link" href="https://duckduckgo.com/l/?uddg=https%3A%2F%2Fexample.com">Title</a></td></tr><tr><td class="result-snippet">Snippet</td></tr></table>`))
	f.Add([]byte(`<html><body>no rows</body></html>`))
	f.Fuzz(func(_ *testing.T, data []byte) {
		if len(data) > 64<<10 {
			return
		}
		_, _ = parseDuckDuckGoResults(data, 5)
	})
}
