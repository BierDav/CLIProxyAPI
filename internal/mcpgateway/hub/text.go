package hub

import (
	"bytes"
	"html"
	"io"
	"mime"
	"mime/quotedprintable"
	"net/mail"
	"strings"

	"github.com/MoeForge/moego/base64"
	"github.com/emersion/go-message/charset"
	xhtml "golang.org/x/net/html"
)

// snippetSourceBytes is how much of a body part is read to build a snippet.
const snippetSourceBytes = 4096

// wordDecoder decodes RFC 2047 encoded words in any charset go-message knows.
var wordDecoder = &mime.WordDecoder{CharsetReader: charset.Reader}

// decodeHeader decodes encoded words in a header value; undecodable input is
// returned unchanged.
func decodeHeader(s string) string {
	if !strings.Contains(s, "=?") {
		return s
	}
	decoded, err := wordDecoder.DecodeHeader(s)
	if err != nil {
		return s
	}
	return decoded
}

// cleanSubject makes a subject safe to return.
func cleanSubject(s string) string {
	return cleanText(decodeHeader(s), subjectRunes)
}

// newAddress returns a cleaned address, or false if it has no address.
func newAddress(name, address string) (MailAddress, bool) {
	address = cleanText(address, 320)
	if address == "" {
		return MailAddress{}, false
	}
	return MailAddress{Name: cleanText(decodeHeader(name), nameRunes), Address: address}, true
}

// parseAddressList parses a header address list. Unparseable input yields
// one entry per comma separated item with the raw text as address.
func parseAddressList(value string) []MailAddress {
	out := []MailAddress{}
	value = strings.TrimSpace(value)
	if value == "" {
		return out
	}
	parser := mail.AddressParser{WordDecoder: wordDecoder}
	list, err := parser.ParseList(value)
	if err != nil {
		for _, part := range strings.Split(value, ",") {
			if a, ok := newAddress("", part); ok && len(out) < maxAddresses {
				out = append(out, a)
			}
		}
		return out
	}
	for _, a := range list {
		if len(out) >= maxAddresses {
			break
		}
		if addr, ok := newAddress(a.Name, a.Address); ok {
			out = append(out, addr)
		}
	}
	return out
}

// bodySnippet turns the start of a body part into a plain-text snippet.
// raw may be cut at any byte; encoding is the Content-Transfer-Encoding,
// charsetName the part's charset and subtype "plain" or "html".
func bodySnippet(raw []byte, encoding, charsetName, subtype string) string {
	data := decodeTransfer(raw, strings.ToLower(encoding))
	if charsetName != "" && !strings.EqualFold(charsetName, "utf-8") && !strings.EqualFold(charsetName, "us-ascii") {
		if r, err := charset.Reader(charsetName, bytes.NewReader(data)); err == nil {
			if converted, errRead := io.ReadAll(io.LimitReader(r, 4*snippetSourceBytes)); errRead == nil || len(converted) > 0 {
				data = converted
			}
		}
	}
	text := string(data)
	if strings.EqualFold(subtype, "html") {
		text = htmlToText(text)
	}
	return cleanText(text, snippetRunes)
}

// decodeTransfer undoes a transfer encoding on a possibly truncated part.
func decodeTransfer(raw []byte, encoding string) []byte {
	switch encoding {
	case "base64":
		clean := make([]byte, 0, len(raw))
		for _, c := range raw {
			if c == '\r' || c == '\n' || c == ' ' || c == '\t' {
				continue
			}
			if c == '=' {
				break
			}
			clean = append(clean, c)
		}
		// The part may be cut anywhere; a lone trailing character cannot be
		// decoded, two or three decode to one or two bytes.
		if len(clean)%4 == 1 {
			clean = clean[:len(clean)-1]
		}
		out := make([]byte, base64.RawStdEncoding.DecodedLen(len(clean)))
		n, err := base64.RawStdEncoding.Decode(out, clean)
		if err != nil && n == 0 {
			return nil
		}
		return out[:n]
	case "quoted-printable":
		// A truncated soft break or escape at the end fails the reader; drop
		// the incomplete tail first.
		if i := bytes.LastIndexByte(raw, '='); i >= 0 && len(raw)-i < 3 {
			raw = raw[:i]
		}
		out, err := io.ReadAll(quotedprintable.NewReader(bytes.NewReader(raw)))
		if err != nil && len(out) == 0 {
			return raw
		}
		return out
	default:
		return raw
	}
}

// htmlToText extracts the visible text of an HTML fragment.
func htmlToText(s string) string {
	tokenizer := xhtml.NewTokenizer(strings.NewReader(s))
	var b strings.Builder
	skip := 0
	for {
		switch tokenizer.Next() {
		case xhtml.ErrorToken:
			return b.String()
		case xhtml.StartTagToken:
			name, _ := tokenizer.TagName()
			switch string(name) {
			case "script", "style", "head", "title":
				skip++
			case "br", "p", "div", "tr", "li":
				b.WriteByte(' ')
			}
		case xhtml.EndTagToken:
			name, _ := tokenizer.TagName()
			switch string(name) {
			case "script", "style", "head", "title":
				if skip > 0 {
					skip--
				}
			case "p", "div", "td", "tr", "li":
				b.WriteByte(' ')
			}
		case xhtml.TextToken:
			if skip == 0 {
				b.Write(tokenizer.Text())
			}
		}
	}
}

// cleanSnippet cleans a provider supplied plain-text preview (Gmail returns
// HTML entities in snippets).
func cleanSnippet(s string) string {
	return cleanText(html.UnescapeString(s), snippetRunes)
}
