// SPDX-License-Identifier: MIT

package platform_test

import (
	"testing"

	"github.com/JayJamieson/ajar/internal/leakcheck"
	"github.com/JayJamieson/ajar/platform"
	"github.com/JayJamieson/ajar/sandbox"
)

func TestURL(t *testing.T) {
	leakcheck.Check(t)
	checks(t, []sandbox.Installer{platform.URL()}, map[string]string{
		`(() => { const u = new URL("HTTPS://u:p@Example.com:8443/a/../b?x=1#f"); return [u.href, u.origin, u.protocol, u.username, u.password, u.host, u.hostname, u.port, u.pathname, u.search, u.hash]; })()`: `{"ok":["https://u:p@example.com:8443/b?x=1#f","https://example.com:8443","https:","u","p","example.com:8443","example.com","8443","/b","?x=1","#f"]}`,
		`new URL("../c", "http://h/a/b/").href`:          `{"ok":"http://h/a/c"}`,
		`new URL("../c", new URL("http://h/a/b/")).href`: `{"ok":"http://h/a/c"}`,
		`new URL("nope")`:             `{"threw":"TypeError: Invalid URL"}`,
		`new URL("/x", "not a base")`: `{"threw":"TypeError: Invalid URL"}`,
		`[URL.canParse("http://h"), URL.canParse("x"), URL.canParse("x", "http://h/")]`: `{"ok":[true,false,true]}`,
		`URL.parse("x")`: `{"ok":null}`,
		`JSON.stringify({ u: new URL("http://h/") })`: `{"ok":"{\"u\":\"http://h/\"}"}`,
		`String(new URL("http://h/p"))`:               `{"ok":"http://h/p"}`,
		`(() => { const u = new URL("http://h:8080/x"); u.protocol = "https"; u.hostname = "Other"; u.port = "443"; u.pathname = "a b"; u.hash = "frag"; return u.href; })()`: `{"ok":"https://other/a%20b#frag"}`,
		`(() => { const u = new URL("http://h/"); try { u.href = "bad"; } catch (e) { return [e.name, u.href]; } })()`:                                                        `{"ok":["TypeError","http://h/"]}`,

		// searchParams stays linked to the URL in both directions.
		`(() => { const u = new URL("http://h/?a=1&b=2&a=3"); return [u.searchParams.get("a"), u.searchParams.getAll("a"), u.searchParams.size]; })()`: `{"ok":["1",["1","3"],3]}`,
		`(() => { const u = new URL("http://h/?a=1"); u.searchParams.append("c d", "é&"); return u.href; })()`:                                         `{"ok":"http://h/?a=1&c+d=%C3%A9%26"}`,
		`(() => { const u = new URL("http://h/?a=1"); u.searchParams.delete("a"); return u.href; })()`:                                                 `{"ok":"http://h/"}`,
		`(() => { const u = new URL("http://h/?z=1"); const p = u.searchParams; u.search = "?y=2"; return [p.get("y"), p.has("z")]; })()`:              `{"ok":["2",false]}`,
		`(() => { const u = new URL("http://h/?b=2&a=1&b=1"); u.searchParams.sort(); return u.search; })()`:                                            `{"ok":"?a=1&b=2&b=1"}`,

		`new URLSearchParams("?a=1&b=x+y&c=%E2%82%AC").toString()`:                                                                             `{"ok":"a=1&b=x+y&c=%E2%82%AC"}`,
		`[...new URLSearchParams({ a: 1, b: "two" })]`:                                                                                         `{"ok":[["a","1"],["b","two"]]}`,
		`[...new URLSearchParams([["a", "1"], ["a", "2"]]).keys()]`:                                                                            `{"ok":["a","a"]}`,
		`new URLSearchParams([["a"]])`:                                                                                                         `{"threw":"TypeError: URLSearchParams: each pair must have exactly two items"}`,
		`(() => { const p = new URLSearchParams("a=1&b=2&a=3"); p.set("a", "9"); return p.toString(); })()`:                                    `{"ok":"a=9&b=2"}`,
		`(() => { const p = new URLSearchParams("a=1&a=2"); p.delete("a", "2"); return [p.toString(), p.has("a", "1"), p.has("a", "2")]; })()`: `{"ok":["a=1",true,false]}`,
		`(() => { const out = []; new URLSearchParams("x=1&y=2").forEach((v, k) => out.push(k + v)); return out; })()`:                         `{"ok":["x1","y2"]}`,
		`new URLSearchParams("q=%FF").get("q")`:                                                                                                `{"ok":"�"}`,
		`Object.prototype.toString.call(new URLSearchParams())`:                                                                                `{"ok":"[object URLSearchParams]"}`,
	})
}
