// SPDX-License-Identifier: MIT

package whatwg

import (
	"reflect"
	"testing"
)

// Cases drawn from the web-platform-tests urltestdata.json and setters tests.
func TestParse(t *testing.T) {
	for _, tc := range []struct{ in, base, want string }{
		{"http://example.com/a/../b", "", "http://example.com/b"},
		{"HTTP://EXAMPLE.COM:80/", "", "http://example.com/"},
		{"https://example.com:443", "", "https://example.com/"},
		{"http://example.com:8080/x?y#z", "", "http://example.com:8080/x?y#z"},
		{"../c?d", "http://h/a/b/", "http://h/a/c?d"},
		{"//other/x", "https://h/a", "https://other/x"},
		{"?q", "http://h/a/b", "http://h/a/b?q"},
		{"#f", "http://h/a?q", "http://h/a?q#f"},
		{"http:", "http://example.org/foo/bar", "http://example.org/foo/bar"},
		{"http::@c:29", "http://example.org/foo/bar", "http://example.org/foo/:@c:29"},
		{"a:\t foo.com", "http://example.org/foo/bar", "a: foo.com"},
		{"http://user:pa ss@h/", "", "http://user:pa%20ss@h/"},
		{"http://[::1]:3000/", "", "http://[::1]:3000/"},
		{"http://[0:0:0:0:0:ffff:7f00:1]/", "", "http://[::ffff:7f00:1]/"},
		{"http://[1:0:0:2:0:0:0:3]/", "", "http://[1:0:0:2::3]/"},
		{"http://[::127.0.0.1]/", "", "http://[::7f00:1]/"},
		{"http://0x7f.1/", "", "http://127.0.0.1/"},
		{"http://4294967295/", "", "http://255.255.255.255/"},
		{"http://example.com./", "", "http://example.com./"},
		{"http://ExAmPle.CoM/", "", "http://example.com/"},
		{"http://%41.com/", "", "http://a.com/"},
		{"http://m\u00fcnchen.de/", "", "http://xn--mnchen-3ya.de/"},
		{"http://\u4f8b\u3002\u30c6\u30b9\u30c8/", "", "http://xn--fsq.xn--zckzah/"},
		{"mailto:Joe@Example.COM", "", "mailto:Joe@Example.COM"},
		{"javascript:alert(1)", "", "javascript:alert(1)"},
		{"file:///C:/x/../y", "", "file:///C:/y"},
		{"file://localhost/etc/passwd", "", "file:///etc/passwd"},
		{"file:c:\\foo\\bar.html", "file:///tmp/mock/path", "file:///c:/foo/bar.html"},
		{"non-spec:/.//p", "", "non-spec:/.//p"},
		{"http://h/a b?c d#e f", "", "http://h/a%20b?c%20d#e%20f"},
		{"http://h/?'", "", "http://h/?%27"},
		{"foo://h/?'", "", "foo://h/?'"},
		{"  http://h/  ", "", "http://h/"},
		{"http://h\t/a\nb", "", "http://h/ab"},
		{"http://f:00000000000000/c", "", "http://f:0/c"},
		{"https://x/\x00y", "", "https://x/%00y"},
		{"sc://\u00f1/x", "", "sc://%C3%B1/x"},
		{"http://a/b/c/./../../g", "", "http://a/g"},
		{"g;x?y#s", "http://a/b/c/d;p?q", "http://a/b/c/g;x?y#s"},
		{"//g", "http://a/b/c/d;p?q", "http://g/"},
		{"..", "http://a/b/c/d;p?q", "http://a/b/"},
	} {
		var base *URL
		if tc.base != "" {
			b, err := Parse(tc.base, nil)
			if err != nil {
				t.Fatalf("base %q: %v", tc.base, err)
			}
			base = b
		}
		u, err := Parse(tc.in, base)
		if err != nil {
			t.Errorf("Parse(%q, %q): %v", tc.in, tc.base, err)
			continue
		}
		if got := u.String(); got != tc.want {
			t.Errorf("Parse(%q, %q) = %q, want %q", tc.in, tc.base, got, tc.want)
		}
	}
}

func TestParseFailures(t *testing.T) {
	for _, in := range []string{
		"http://192.168.0.257/", "http://1.2.3.4.5/", "http://f:b/c", "http://f:999999/c",
		"http://user@/www.example.com", "http:/:@/www.example.com", "http://[1::2::3]/",
		"http://[::1.2.3.]/", "http://a%25b/", "sc://a b/", "http://", "relative/path",
		"http://[::1/", "http://xn--a/",
	} {
		if u, err := Parse(in, nil); err == nil {
			t.Errorf("Parse(%q) = %q, want failure", in, u)
		}
	}
}

func TestParts(t *testing.T) {
	u, err := Parse("https://u:p@example.com:8443/a/b?x=1#frag", nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"href": "https://u:p@example.com:8443/a/b?x=1#frag", "origin": "https://example.com:8443",
		"protocol": "https:", "username": "u", "password": "p", "host": "example.com:8443",
		"hostname": "example.com", "port": "8443", "pathname": "/a/b", "search": "?x=1", "hash": "#frag", "query": "x=1",
	}
	if got := u.Parts(); !reflect.DeepEqual(got, want) {
		t.Errorf("Parts() = %v\nwant %v", got, want)
	}
	for in, origin := range map[string]string{
		"mailto:x": "null", "blob:https://a.com/uuid": "https://a.com", "file:///x": "null", "ws://h:80/": "ws://h",
	} {
		u, _ := Parse(in, nil)
		if got := u.Origin(); got != origin {
			t.Errorf("origin of %q = %q, want %q", in, got, origin)
		}
	}
}

func TestSetters(t *testing.T) {
	for _, tc := range []struct{ href, prop, value, want string }{
		{"http://h/", "protocol", "https", "https://h/"},
		{"http://h/", "protocol", "foo", "http://h/"},
		{"mailto:x", "protocol", "http", "mailto:x"},
		{"https://h:80/", "protocol", "http", "http://h/"},
		{"http://h:8080/x", "host", "other:99", "http://other:99/x"},
		{"http://h:8080/x", "host", "other.com:abc", "http://other.com:8080/x"},
		{"http://h/x", "hostname", "a:1", "http://h/x"},
		{"http://h/x", "hostname", "NEW.example", "http://new.example/x"},
		{"http://h/", "port", "8080abc", "http://h:8080/"},
		{"http://h:1/", "port", "", "http://h/"},
		{"http://h:1/", "port", "99999", "http://h:1/"},
		{"http://h:1/", "port", "80", "http://h/"},
		{"file:///x", "port", "1", "file:///x"},
		{"http://h/a?q", "pathname", "b c", "http://h/b%20c?q"},
		{"mailto:x", "pathname", "y", "mailto:x"},
		{"http://h/", "search", "a=1 2", "http://h/?a=1%202"},
		{"http://h/?a", "search", "", "http://h/"},
		{"http://h/", "search", "??x#y", "http://h/??x%23y"},
		{"http://h/", "hash", "x y", "http://h/#x%20y"},
		{"http://h/#x", "hash", "", "http://h/"},
		{"http://h/", "username", "a@b", "http://a%40b@h/"},
		{"http://u@h/", "password", "p:w", "http://u:p%3Aw@h/"},
		{"file:///x", "username", "u", "file:///x"},
		// A space before ? or # in an opaque path is encoded, so it survives.
		{"data:space    ?query", "search", "", "data:space   %20"},
		{"http://h/", "href", "https://other/x", "https://other/x"},
	} {
		u, err := Parse(tc.href, nil)
		if err != nil {
			t.Fatalf("%q: %v", tc.href, err)
		}
		if err := u.Set(tc.prop, tc.value); err != nil {
			t.Errorf("%s.%s = %q: %v", tc.href, tc.prop, tc.value, err)
			continue
		}
		if got := u.String(); got != tc.want {
			t.Errorf("%s.%s = %q: href %q, want %q", tc.href, tc.prop, tc.value, got, tc.want)
		}
	}
	u, _ := Parse("http://h/", nil)
	if u.Set("href", "not a url") == nil {
		t.Error("href setter accepted an invalid URL")
	}
}

func TestForm(t *testing.T) {
	got := FormParse("a=1&b=x+y&&c&d=%E2%82%AC&e=%zz&=v&f=%FF")
	want := [][2]string{{"a", "1"}, {"b", "x y"}, {"c", ""}, {"d", "\u20ac"}, {"e", "%zz"}, {"", "v"}, {"f", "\ufffd"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("FormParse = %q\nwant %q", got, want)
	}
	if got := FormEncode("a b&c=d/\u20ac*-._~!"); got != "a+b%26c%3Dd%2F%E2%82%AC*-._%7E%21" {
		t.Errorf("FormEncode = %q", got)
	}
}

func TestPunycode(t *testing.T) {
	for in, want := range map[string]string{"m\u00fcnchen": "mnchen-3ya", "\u4f8b": "fsq", "b\u00fccher": "bcher-kva"} {
		got, ok := punyEncode(in)
		if !ok || got != want {
			t.Errorf("punyEncode(%q) = %q, want %q", in, got, want)
		}
		back, ok := punyDecode(want)
		if !ok || back != in {
			t.Errorf("punyDecode(%q) = %q, want %q", want, back, in)
		}
	}
}
