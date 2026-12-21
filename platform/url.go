// SPDX-License-Identifier: MIT

package platform

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/JayJamieson/ajar/platform/internal/whatwg"
	"github.com/JayJamieson/ajar/sandbox"
	"github.com/hajimehoshi/ekuma"
)

// URL installs URL and URLSearchParams from the WHATWG URL Standard. The
// parser is a Go port of the standard's state machine. Hostnames are
// lowercased and Punycode-encoded, but the full UTS #46 mapping and Unicode
// normalization are not applied, so unusual internationalized hostnames can
// serialize differently from a browser. URL.createObjectURL is not provided.
func URL() sandbox.Installer {
	return sandbox.InstallerFunc(func(h sandbox.Host) error {
		vm := h.VM()
		parse := vm.FuncOf("parse", func(_ context.Context, _ ekuma.Value, args []ekuma.Value) (any, error) {
			var base *whatwg.URL
			if !args[1].IsUndefined() {
				b, err := whatwg.Parse(args[1].String(), nil)
				if err != nil {
					return nil, nil
				}
				base = b
			}
			u, err := whatwg.Parse(args[0].String(), base)
			if err != nil {
				return nil, nil
			}
			return urlParts(u)
		})
		set := vm.FuncOf("set", func(_ context.Context, _ ekuma.Value, args []ekuma.Value) (any, error) {
			u, err := urlState(args[0].String())
			if err != nil {
				return nil, err
			}
			if err := u.Set(args[1].String(), args[2].String()); err != nil {
				return nil, nil
			}
			return urlParts(u)
		})
		setQuery := vm.FuncOf("setQuery", func(_ context.Context, _ ekuma.Value, args []ekuma.Value) (any, error) {
			u, err := urlState(args[0].String())
			if err != nil {
				return nil, err
			}
			var q *string
			if !args[1].IsNull() {
				s := args[1].String()
				q = &s
			}
			u.SetQuery(q)
			return urlParts(u)
		})
		formParse := vm.FuncOf("formParse", func(_ context.Context, _ ekuma.Value, args []ekuma.Value) (any, error) {
			pairs := whatwg.FormParse(args[0].String())
			out := make([]any, len(pairs))
			for i, p := range pairs {
				out[i] = []any{p[0], p[1]}
			}
			return out, nil
		})
		formSerialize := vm.FuncOf("formSerialize", func(_ context.Context, _ ekuma.Value, args []ekuma.Value) (any, error) {
			var pairs [][2]string
			if err := json.Unmarshal([]byte(args[0].String()), &pairs); err != nil {
				return nil, err
			}
			var b strings.Builder
			for i, p := range pairs {
				if i > 0 {
					b.WriteByte('&')
				}
				b.WriteString(whatwg.FormEncode(p[0]))
				b.WriteByte('=')
				b.WriteString(whatwg.FormEncode(p[1]))
			}
			return b.String(), nil
		})
		return run(vm, &urlShim, parse, set, setQuery, formParse, formSerialize)
	})
}

// urlParts returns the getters' values and the record's state, which the
// JavaScript URL object holds and passes back to its setters.
func urlParts(u *whatwg.URL) (any, error) {
	state, err := json.Marshal(u)
	if err != nil {
		return nil, err
	}
	parts := u.Parts()
	parts["state"] = string(state)
	return parts, nil
}

func urlState(state string) (*whatwg.URL, error) {
	u := &whatwg.URL{}
	return u, json.Unmarshal([]byte(state), u)
}

var urlShim = newShim("ajar:url", `(parse, set, setQuery, formParse, formSerialize) => {
	const define = (name, value) =>
		Object.defineProperty(globalThis, name, { value, writable: true, configurable: true, enumerable: false });
	const { stringify } = JSON;
	const usv = (v) => String(v).toWellFormed();
	const optional = (v) => v === undefined ? undefined : usv(v);
	let params; // URLSearchParams internals for URL
	let urls;   // URL internals for URLSearchParams

	class URLSearchParams {
		#list = [];
		#url = null;
		static {
			params = {
				create(url, query) { const p = new URLSearchParams(); p.#url = url; p.#list = query === null ? [] : formParse(query); return p; },
				reset(p, query) { p.#list = query === null ? [] : formParse(query); },
			};
		}
		constructor(init = undefined) {
			if (init === undefined) return;
			if ((typeof init === "object" && init !== null) || typeof init === "function") {
				if (init[Symbol.iterator] !== undefined) {
					for (const pair of init) {
						const p = [...pair];
						if (p.length !== 2) throw new TypeError("URLSearchParams: each pair must have exactly two items");
						this.#list.push([usv(p[0]), usv(p[1])]);
					}
				} else {
					for (const key of Reflect.ownKeys(init)) {
						const desc = Reflect.getOwnPropertyDescriptor(init, key);
						if (desc !== undefined && desc.enumerable && typeof key === "string") this.#list.push([usv(key), usv(init[key])]);
					}
				}
				return;
			}
			let s = usv(init);
			if (s.startsWith("?")) s = s.slice(1);
			this.#list = formParse(s);
		}
		#update() {
			if (this.#url === null) return;
			const q = this.#list.length ? formSerialize(stringify(this.#list)) : null;
			urls.updateQuery(this.#url, q === "" ? null : q);
		}
		get size() { return this.#list.length; }
		append(name, value) { this.#list.push([usv(name), usv(value)]); this.#update(); }
		delete(name, value = undefined) {
			name = usv(name); value = optional(value);
			this.#list = this.#list.filter(([n, v]) => !(n === name && (value === undefined || v === value)));
			this.#update();
		}
		get(name) { name = usv(name); const p = this.#list.find(([n]) => n === name); return p ? p[1] : null; }
		getAll(name) { name = usv(name); return this.#list.filter(([n]) => n === name).map(([, v]) => v); }
		has(name, value = undefined) {
			name = usv(name); value = optional(value);
			return this.#list.some(([n, v]) => n === name && (value === undefined || v === value));
		}
		set(name, value) {
			name = usv(name); value = usv(value);
			const i = this.#list.findIndex(([n]) => n === name);
			if (i === -1) this.#list.push([name, value]);
			else {
				this.#list[i][1] = value;
				this.#list = this.#list.filter(([n], j) => j <= i || n !== name);
			}
			this.#update();
		}
		sort() {
			this.#list.sort(([a], [b]) => (a < b ? -1 : a > b ? 1 : 0));
			this.#update();
		}
		toString() { return formSerialize(stringify(this.#list)); }
		forEach(callback, thisArg = undefined) {
			if (typeof callback !== "function") throw new TypeError("URLSearchParams.forEach: callback must be a function");
			for (let i = 0; i < this.#list.length; i++) {
				const [n, v] = this.#list[i];
				callback.call(thisArg, v, n, this);
			}
		}
		*#iterate(kind) {
			for (let i = 0; i < this.#list.length; i++) {
				const [n, v] = this.#list[i];
				yield kind === "keys" ? n : kind === "values" ? v : [n, v];
			}
		}
		entries() { return this.#iterate("entries"); }
		keys() { return this.#iterate("keys"); }
		values() { return this.#iterate("values"); }
		[Symbol.iterator]() { return this.#iterate("entries"); }
	}
	Object.defineProperty(URLSearchParams.prototype, Symbol.toStringTag, { value: "URLSearchParams", configurable: true });

	const invalid = () => new TypeError("Invalid URL");
	class URL {
		#parts;
		#params;
		static {
			urls = { updateQuery(url, q) { url.#parts = setQuery(url.#parts.state, q); } };
		}
		constructor(url, base = undefined) {
			const parts = parse(usv(url), optional(base));
			if (parts === null) throw invalid();
			this.#parts = parts;
			this.#params = params.create(this, parts.query);
		}
		static canParse(url, base = undefined) { return parse(usv(url), optional(base)) !== null; }
		static parse(url, base = undefined) { try { return new URL(url, base); } catch { return null; } }
		#set(prop, value) { this.#parts = set(this.#parts.state, prop, usv(value)); }
		get href() { return this.#parts.href; }
		set href(v) {
			const parts = set(this.#parts.state, "href", usv(v));
			if (parts === null) throw invalid();
			this.#parts = parts;
			params.reset(this.#params, parts.query);
		}
		get origin() { return this.#parts.origin; }
		get protocol() { return this.#parts.protocol; }
		set protocol(v) { this.#set("protocol", v); }
		get username() { return this.#parts.username; }
		set username(v) { this.#set("username", v); }
		get password() { return this.#parts.password; }
		set password(v) { this.#set("password", v); }
		get host() { return this.#parts.host; }
		set host(v) { this.#set("host", v); }
		get hostname() { return this.#parts.hostname; }
		set hostname(v) { this.#set("hostname", v); }
		get port() { return this.#parts.port; }
		set port(v) { this.#set("port", v); }
		get pathname() { return this.#parts.pathname; }
		set pathname(v) { this.#set("pathname", v); }
		get search() { return this.#parts.search; }
		set search(v) { this.#set("search", v); params.reset(this.#params, this.#parts.query); }
		get searchParams() { return this.#params; }
		get hash() { return this.#parts.hash; }
		set hash(v) { this.#set("hash", v); }
		toString() { return this.#parts.href; }
		toJSON() { return this.#parts.href; }
	}
	Object.defineProperty(URL.prototype, Symbol.toStringTag, { value: "URL", configurable: true });
	define("URL", URL);
	define("URLSearchParams", URLSearchParams);
}`)
