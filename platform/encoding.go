// SPDX-License-Identifier: MIT

package platform

import (
	"context"
	"strings"
	"unicode/utf8"

	"github.com/JayJamieson/ajar/sandbox"
	"github.com/hajimehoshi/ekuma"
)

// Encoding installs TextEncoder, TextDecoder (UTF-8 only, as WHATWG Encoding
// requires of TextEncoder and as the Contracts limit TextDecoder), atob and
// btoa. Errors that the web platform raises as DOMException are Error objects
// with the DOMException's name, such as "InvalidCharacterError", because the
// sandbox has no DOMException.
func Encoding() sandbox.Installer {
	return sandbox.InstallerFunc(func(h sandbox.Host) error {
		vm := h.VM()
		u8, err := vm.Global().Get(context.Background(), "Uint8Array")
		if err != nil {
			return err
		}
		encode := vm.FuncOf("encode", func(ctx context.Context, _ ekuma.Value, args []ekuma.Value) (any, error) {
			// String replaces lone surrogates with U+FFFD, as USVString conversion does.
			return newBytes(ctx, u8, []byte(args[0].String()))
		})
		decode := vm.FuncOf("decode", func(_ context.Context, _ ekuma.Value, args []ekuma.Value) (any, error) {
			text, pending, ok := decodeUTF8(bytesOf(args[0], args[1].Int()), args[2].Bool(), args[3].Bool())
			if !ok {
				return nil, nil // the shim throws the TypeError
			}
			return []any{text, pending}, nil
		})
		return run(vm, &encodingShim, encode, decode)
	})
}

// bytesOf copies the first n bytes of the Uint8Array v.
func bytesOf(v ekuma.Value, n int) []byte {
	b := make([]byte, n)
	return b[:ekuma.CopyBytesToGo(b, v)]
}

// newBytes returns a new Uint8Array holding a copy of b.
func newBytes(ctx context.Context, u8 ekuma.Value, b []byte) (ekuma.Value, error) {
	arr, err := u8.New(ctx, len(b))
	if err != nil {
		return ekuma.Value{}, err
	}
	ekuma.CopyBytesToJS(arr, b)
	return arr, nil
}

// decodeUTF8 is the WHATWG UTF-8 decoder. It replaces each maximal invalid
// subsequence with U+FFFD, or reports !ok when fatal. When stream is set, an
// incomplete sequence at the end is left undecoded and its length returned as
// pending.
func decodeUTF8(b []byte, fatal, stream bool) (text string, pending int, ok bool) {
	var sb strings.Builder
	sb.Grow(len(b))
	for i := 0; i < len(b); {
		c := b[i]
		if c < utf8.RuneSelf {
			sb.WriteByte(c)
			i++
			continue
		}
		var need int
		var cp rune
		lower, upper := byte(0x80), byte(0xBF)
		switch {
		case c >= 0xC2 && c <= 0xDF:
			need, cp = 1, rune(c&0x1F)
		case c >= 0xE0 && c <= 0xEF:
			need, cp = 2, rune(c&0x0F)
			if c == 0xE0 {
				lower = 0xA0
			} else if c == 0xED {
				upper = 0x9F
			}
		case c >= 0xF0 && c <= 0xF4:
			need, cp = 3, rune(c&0x07)
			if c == 0xF0 {
				lower = 0x90
			} else if c == 0xF4 {
				upper = 0x8F
			}
		default:
			if fatal {
				return "", 0, false
			}
			sb.WriteRune(utf8.RuneError)
			i++
			continue
		}
		j, valid := i+1, true
		for range need {
			if j == len(b) {
				if stream {
					return sb.String(), len(b) - i, true
				}
				valid = false
				break
			}
			if b[j] < lower || b[j] > upper {
				valid = false // the byte at j starts the next sequence
				break
			}
			cp = cp<<6 | rune(b[j]&0x3F)
			lower, upper = 0x80, 0xBF
			j++
		}
		if !valid {
			if fatal {
				return "", 0, false
			}
			sb.WriteRune(utf8.RuneError)
		} else {
			sb.WriteRune(cp)
		}
		i = j
	}
	return sb.String(), 0, true
}

var encodingShim = newShim("ajar:encoding", `(encode, decode) => {
	const define = (name, value) =>
		Object.defineProperty(globalThis, name, { value, writable: true, configurable: true, enumerable: false });
	const domError = (name, message) => { const e = new Error(message); e.name = name; return e; };
	const U8 = Uint8Array, isView = ArrayBuffer.isView;
	const toBase64 = U8.prototype.toBase64, fromBase64 = U8.fromBase64;
	const fromCharCode = String.fromCharCode;

	class TextEncoder {
		get encoding() { return "utf-8"; }
		encode(input = "") { return encode(String(input)); }
		encodeInto(source, destination) {
			if (!(destination instanceof U8)) throw new TypeError("encodeInto: destination must be a Uint8Array");
			source = String(source);
			let read = 0, written = 0;
			const room = destination.length;
			for (let i = 0; i < source.length;) {
				let cp = source.codePointAt(i);
				const units = cp > 0xffff ? 2 : 1;
				if (cp >= 0xd800 && cp <= 0xdfff) cp = 0xfffd;
				const n = cp < 0x80 ? 1 : cp < 0x800 ? 2 : cp < 0x10000 ? 3 : 4;
				if (written + n > room) break;
				if (n === 1) destination[written] = cp;
				else {
					const lead = [0, 0, 0xc0, 0xe0, 0xf0][n];
					for (let k = n - 1; k > 0; k--) { destination[written + k] = 0x80 | (cp & 0x3f); cp >>= 6; }
					destination[written] = lead | cp;
				}
				written += n; read += units; i += units;
			}
			return { read, written };
		}
	}
	Object.defineProperty(TextEncoder.prototype, Symbol.toStringTag, { value: "TextEncoder", configurable: true });

	const labels = new Set(["unicode-1-1-utf-8", "unicode11utf8", "unicode20utf8", "utf-8", "utf8", "x-unicode20utf8"]);
	const bytesOf = (input) => {
		if (input === undefined) return new U8(0);
		if (isView(input)) return new U8(input.buffer, input.byteOffset, input.byteLength);
		if (input instanceof ArrayBuffer || (typeof SharedArrayBuffer === "function" && input instanceof SharedArrayBuffer)) return new U8(input);
		throw new TypeError("decode: input must be an ArrayBuffer or a view of one");
	};
	class TextDecoder {
		#fatal; #ignoreBOM; #pending = new U8(0); #bomSeen = false;
		constructor(label = "utf-8", options = {}) {
			label = String(label).trim().toLowerCase();
			if (!labels.has(label)) throw new RangeError("TextDecoder: unsupported encoding " + JSON.stringify(label));
			options = options ?? {};
			this.#fatal = Boolean(options.fatal);
			this.#ignoreBOM = Boolean(options.ignoreBOM);
		}
		get encoding() { return "utf-8"; }
		get fatal() { return this.#fatal; }
		get ignoreBOM() { return this.#ignoreBOM; }
		decode(input, options = {}) {
			const stream = Boolean(options?.stream);
			let bytes = bytesOf(input);
			if (this.#pending.length) {
				const joined = new U8(this.#pending.length + bytes.length);
				joined.set(this.#pending);
				joined.set(bytes, this.#pending.length);
				bytes = joined;
			}
			const out = decode(bytes, bytes.length, this.#fatal, stream);
			if (out === null) {
				this.#pending = new U8(0);
				this.#bomSeen = false;
				throw new TypeError("TextDecoder: the encoded data is not valid UTF-8");
			}
			let [text, pending] = out;
			this.#pending = pending ? bytes.slice(bytes.length - pending) : new U8(0);
			if (!this.#ignoreBOM && !this.#bomSeen && text.length > 0) {
				if (text.charCodeAt(0) === 0xfeff) text = text.slice(1);
				this.#bomSeen = true;
			}
			if (!stream) this.#bomSeen = false;
			return text;
		}
	}
	Object.defineProperty(TextDecoder.prototype, Symbol.toStringTag, { value: "TextDecoder", configurable: true });

	function btoa(data) {
		const s = String(data);
		const bytes = new U8(s.length);
		for (let i = 0; i < s.length; i++) {
			const c = s.charCodeAt(i);
			if (c > 0xff) throw domError("InvalidCharacterError", "btoa: the string has a character outside Latin-1");
			bytes[i] = c;
		}
		return toBase64.call(bytes);
	}
	function atob(data) {
		let s = String(data).replace(/[\t\n\f\r ]/g, "");
		if (s.length % 4 === 0) s = s.replace(/==?$/, "");
		if (s.length % 4 === 1 || /[^A-Za-z0-9+/]/.test(s)) {
			throw domError("InvalidCharacterError", "atob: the string is not valid base64");
		}
		const bytes = fromBase64(s);
		let out = "";
		for (let i = 0; i < bytes.length; i += 0x8000) out += fromCharCode(...bytes.subarray(i, i + 0x8000));
		return out;
	}
	define("TextEncoder", TextEncoder);
	define("TextDecoder", TextDecoder);
	define("btoa", btoa);
	define("atob", atob);
}`)
