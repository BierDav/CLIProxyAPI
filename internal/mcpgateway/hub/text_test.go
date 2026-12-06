package hub

import (
	"net"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestBodySnippet(t *testing.T) {
	long := strings.Repeat("wörter ", 200)
	b64 := base64.StdEncoding.EncodeToString([]byte("Hallo Welt, schöne Grüße"))
	tests := []struct {
		name                       string
		raw, encoding, cs, subtype string
		want                       string
	}{
		{"plain", "Hi  there\r\n\r\nsecond\tline", "7bit", "utf-8", "plain", "Hi there second line"},
		{"base64 cut mid quantum", b64[:len(b64)-3], "base64", "utf-8", "plain", "Hallo Welt, schöne Grü"},
		{"base64 with line breaks", b64[:8] + "\r\n" + b64[8:], "BASE64", "", "plain", "Hallo Welt, schöne Grüße"},
		{"quoted-printable cut in escape", "Gr=C3=BC=C3=9Fe =\r\naus Linz =C3", "quoted-printable", "utf-8", "plain", "Grüße aus Linz"},
		{"latin1", "Gr\xfc\xdfe", "8bit", "iso-8859-1", "plain", "Grüße"},
		{"html", "<html><head><title>T</title><script>x()</script></head><body><p>One</p><p>Two&amp;three</p></body></html>", "", "", "html", "One Two&three"},
		{"control characters", "a\x00b\x1bc​d", "", "", "plain", "a b c d"},
		{"capped", long, "", "", "plain", strings.TrimSpace(string([]rune(strings.Repeat("wörter ", 200))[:snippetRunes]))},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := bodySnippet([]byte(tc.raw), tc.encoding, tc.cs, tc.subtype)
			if got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
			if n := len([]rune(got)); n > snippetRunes {
				t.Errorf("snippet has %d runes", n)
			}
		})
	}
}

func TestAddressesAndHeaders(t *testing.T) {
	if got := decodeHeader("=?iso-8859-1?q?J=FCrgen?= M"); got != "Jürgen M" {
		t.Errorf("decodeHeader = %q", got)
	}
	if got := cleanSubject("=?utf-8?b?" + base64.StdEncoding.EncodeToString([]byte("Prüfung\nmorgen")) + "?="); got != "Prüfung morgen" {
		t.Errorf("cleanSubject = %q", got)
	}
	list := parseAddressList(`"Müller, Hans" <hans@example.de>, =?utf-8?q?Zo=C3=AB?= <zoe@example.org>`)
	if len(list) != 2 || list[0].Name != "Müller, Hans" || list[1].Name != "Zoë" || list[1].Address != "zoe@example.org" {
		t.Errorf("parsed = %+v", list)
	}
	broken := parseAddressList("undisclosed-recipients:;, <<<bad")
	if len(broken) == 0 {
		t.Error("unparseable list dropped entirely")
	}
	var many []string
	for range maxAddresses + 10 {
		many = append(many, "x@example.com")
	}
	if got := parseAddressList(strings.Join(many, ", ")); len(got) != maxAddresses {
		t.Errorf("address list not capped: %d", len(got))
	}
}

func TestMailUnsupportedProviderAndTimeout(t *testing.T) {
	// An IMAP server that accepts connections and never answers.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	var conns []net.Conn
	go func() {
		for {
			c, errAccept := listener.Accept()
			if errAccept != nil {
				return
			}
			conns = append(conns, c)
		}
	}()
	addr := listener.Addr().(*net.TCPAddr)
	e := newMailEnv(t, "jmap")
	e.h.accounts.Mailboxes = append(e.h.accounts.Mailboxes,
		config.MCPMailboxAccount{Alias: "hung", Provider: "imap", Email: "x@example.com", Password: "p", Host: "127.0.0.1", Port: addr.Port},
		config.MCPMailboxAccount{Alias: "pop", Provider: "pop3"},
	)
	e.h.timeout = 400 * time.Millisecond

	start := time.Now()
	out := e.call(t, "", 0)
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("call took %v despite the deadline", elapsed)
	}
	if st := statusOf(t, out, "mailbox:hung"); st.Status != statusError || !strings.Contains(st.Error, "deadline") {
		t.Errorf("hung status = %+v", st)
	}
	if st := statusOf(t, out, "mailbox:pop"); st.Status != statusError || st.Provider != "pop3" || !strings.Contains(st.Error, "unsupported") {
		t.Errorf("pop status = %+v", st)
	}
	if st := statusOf(t, out, jmapID); st.Status != statusBaseline {
		t.Errorf("jmap status = %+v", st)
	}
}
