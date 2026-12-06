package hub

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/backend"
	"github.com/emersion/go-imap/backend/memory"
	"github.com/emersion/go-imap/server"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

var testNow = time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

// fakeClock is a settable clock.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = t
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

// ---- Google (token, Gmail, People) ----

type gmailMsg struct {
	id, thread string
	received   time.Time
	inbox      bool
	headers    map[string]string
	snippet    string
}

type fakeGmailRecord struct {
	id  uint64
	msg string
}

type fakeGoogle struct {
	mu sync.Mutex
	t  *testing.T

	tokenCalls  int
	tokenExpiry int64
	// rejectToken makes the next API call with this token answer 401.
	rejectToken string
	issued      int

	historyID  uint64
	minHistory uint64
	records    []fakeGmailRecord
	messages   map[string]*gmailMsg
	pageSize   int
	gmailFail  bool
	nextID     int

	people      map[string]*googlePerson
	starred     map[string]bool
	syncChanges []googlePerson
	lastQuery   url.Values
	lastBody    []byte
	modifyCalls int
}

func newFakeGoogle(t *testing.T) (*fakeGoogle, *httptest.Server) {
	g := &fakeGoogle{t: t, historyID: 1000, messages: map[string]*gmailMsg{}, pageSize: 500, tokenExpiry: 3600,
		people: map[string]*googlePerson{}, starred: map[string]bool{}}
	srv := httptest.NewServer(g)
	t.Cleanup(srv.Close)
	return g, srv
}

// addMail adds a message as a new history record and returns its id.
func (g *fakeGoogle) addMail(received time.Time, inbox bool, subject string) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.nextID++
	id := fmt.Sprintf("m%03d", g.nextID)
	g.historyID++
	g.records = append(g.records, fakeGmailRecord{id: g.historyID, msg: id})
	g.messages[id] = &gmailMsg{id: id, thread: "t" + id, received: received, inbox: inbox, snippet: "Hello &amp; welcome " + subject,
		headers: map[string]string{
			"From":       `"Alice Example" <alice@example.com>`,
			"To":         "me@example.com, Bob <bob@example.com>",
			"Subject":    subject,
			"Date":       received.Format(time.RFC1123Z),
			"Message-ID": "<" + id + "@example.com>",
		}}
	g.historyID += 3 // unrelated records in between
	return id
}

func (g *fakeGoogle) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if r.URL.Path == "/token" {
		g.handleToken(w, r)
		return
	}
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !strings.HasPrefix(token, "access-") {
		writeJSON(w, 401, map[string]any{"error": map[string]any{"message": "no token", "status": "UNAUTHENTICATED"}})
		return
	}
	if g.rejectToken != "" && token == g.rejectToken {
		g.rejectToken = ""
		writeJSON(w, 401, map[string]any{"error": map[string]any{"message": "expired", "status": "UNAUTHENTICATED"}})
		return
	}
	switch {
	case strings.HasPrefix(r.URL.Path, "/gmail/v1/users/me/"):
		g.handleGmail(w, r, strings.TrimPrefix(r.URL.Path, "/gmail/v1/users/me/"))
	case strings.HasPrefix(r.URL.Path, "/v1/"):
		g.handlePeople(w, r, strings.TrimPrefix(r.URL.Path, "/v1/"))
	default:
		http.NotFound(w, r)
	}
}

func (g *fakeGoogle) handleToken(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", 400)
		return
	}
	if r.Form.Get("grant_type") != "refresh_token" || r.Form.Get("refresh_token") != "refresh-1" ||
		r.Form.Get("client_id") != "client-id" || r.Form.Get("client_secret") != "client-secret" {
		writeJSON(w, 400, map[string]any{"error": "invalid_grant", "error_description": "Bad Request"})
		return
	}
	g.tokenCalls++
	g.issued++
	writeJSON(w, 200, map[string]any{"access_token": fmt.Sprintf("access-%d", g.issued), "expires_in": g.tokenExpiry, "token_type": "Bearer"})
}

func (g *fakeGoogle) handleGmail(w http.ResponseWriter, r *http.Request, path string) {
	if g.gmailFail {
		writeJSON(w, 500, map[string]any{"error": map[string]any{"message": "backend error", "status": "INTERNAL"}})
		return
	}
	q := r.URL.Query()
	switch {
	case path == "profile":
		writeJSON(w, 200, map[string]any{"emailAddress": "me@example.com", "historyId": strconv.FormatUint(g.historyID, 10)})
	case path == "history":
		start, _ := strconv.ParseUint(q.Get("startHistoryId"), 10, 64)
		if start < g.minHistory {
			writeJSON(w, 404, map[string]any{"error": map[string]any{"message": "Requested entity was not found.", "status": "NOT_FOUND"}})
			return
		}
		if q.Get("historyTypes") != "messageAdded" || q.Get("labelId") != "INBOX" {
			g.t.Errorf("history query = %v", q)
		}
		var matching []fakeGmailRecord
		for _, rec := range g.records {
			// Like Gmail, include the record at startHistoryId itself.
			if rec.id >= start && g.messages[rec.msg].inbox {
				matching = append(matching, rec)
			}
		}
		offset, _ := strconv.Atoi(q.Get("pageToken"))
		end := min(offset+g.pageSize, len(matching))
		var history []any
		for _, rec := range matching[offset:end] {
			labels := []string{"UNREAD", "INBOX"}
			history = append(history, map[string]any{
				"id":            strconv.FormatUint(rec.id, 10),
				"messages":      []any{map[string]any{"id": rec.msg}},
				"messagesAdded": []any{map[string]any{"message": map[string]any{"id": rec.msg, "labelIds": labels}}},
			})
		}
		resp := map[string]any{"historyId": strconv.FormatUint(g.historyID, 10)}
		if len(history) > 0 {
			resp["history"] = history
		}
		if end < len(matching) {
			resp["nextPageToken"] = strconv.Itoa(end)
		}
		writeJSON(w, 200, resp)
	case path == "messages":
		var after int64
		for _, part := range strings.Fields(q.Get("q")) {
			if v, ok := strings.CutPrefix(part, "after:"); ok {
				after, _ = strconv.ParseInt(v, 10, 64)
			}
		}
		var list []*gmailMsg
		for _, m := range g.messages {
			if m.inbox && m.received.Unix() > after {
				list = append(list, m)
			}
		}
		slices.SortFunc(list, func(a, b *gmailMsg) int { return b.received.Compare(a.received) })
		var out []any
		for _, m := range list {
			out = append(out, map[string]any{"id": m.id, "threadId": m.thread})
		}
		writeJSON(w, 200, map[string]any{"messages": out, "resultSizeEstimate": len(out)})
	case strings.HasPrefix(path, "messages/"):
		m, ok := g.messages[strings.TrimPrefix(path, "messages/")]
		if !ok {
			writeJSON(w, 404, map[string]any{"error": map[string]any{"message": "not found", "status": "NOT_FOUND"}})
			return
		}
		if q.Get("format") != "metadata" || len(q["metadataHeaders"]) != 6 {
			g.t.Errorf("messages.get query = %v", q)
		}
		var headers []any
		for name, value := range m.headers {
			headers = append(headers, map[string]any{"name": name, "value": value})
		}
		writeJSON(w, 200, map[string]any{
			"id": m.id, "threadId": m.thread, "snippet": m.snippet, "labelIds": []string{"INBOX"},
			"internalDate": strconv.FormatInt(m.received.UnixMilli(), 10),
			"payload":      map[string]any{"headers": headers},
		})
	default:
		http.NotFound(w, r)
	}
}

func (g *fakeGoogle) person(rn string) map[string]any {
	p := *g.people[rn]
	data, _ := json.Marshal(p)
	var out map[string]any
	_ = json.Unmarshal(data, &out)
	if g.starred[rn] {
		out["memberships"] = []any{
			map[string]any{"contactGroupMembership": map[string]any{"contactGroupResourceName": "contactGroups/myContacts"}},
			map[string]any{"contactGroupMembership": map[string]any{"contactGroupResourceName": starredGroup}},
		}
	}
	return out
}

func (g *fakeGoogle) bumpEtag(rn string) {
	p := g.people[rn]
	n, _ := strconv.Atoi(strings.TrimPrefix(p.Etag, "etag-"))
	p.Etag = fmt.Sprintf("etag-%d", n+1)
}

func (g *fakeGoogle) handlePeople(w http.ResponseWriter, r *http.Request, path string) {
	q := r.URL.Query()
	g.lastQuery = q
	body, _ := io.ReadAll(r.Body)
	g.lastBody = body
	switch {
	case path == "people/me/connections":
		if q.Get("personFields") != personFields {
			g.t.Errorf("personFields = %q", q.Get("personFields"))
		}
		switch q.Get("syncToken") {
		case "":
			var names []string
			for rn := range g.people {
				names = append(names, rn)
			}
			slices.Sort(names)
			size, _ := strconv.Atoi(q.Get("pageSize"))
			offset, _ := strconv.Atoi(q.Get("pageToken"))
			end := min(offset+size, len(names))
			var conns []any
			for _, rn := range names[offset:end] {
				conns = append(conns, g.person(rn))
			}
			resp := map[string]any{"connections": conns, "totalPeople": len(names)}
			if end < len(names) {
				resp["nextPageToken"] = strconv.Itoa(end)
			} else if q.Get("requestSyncToken") == "true" {
				resp["nextSyncToken"] = "sync-1"
			}
			writeJSON(w, 200, resp)
		case "sync-1":
			resp := map[string]any{"connections": g.syncChanges, "nextSyncToken": "sync-2"}
			writeJSON(w, 200, resp)
		default:
			writeJSON(w, 400, map[string]any{"error": map[string]any{
				"code": 400, "message": "Sync token is expired. Clear local cache and retry call without the sync token.", "status": "FAILED_PRECONDITION",
				"details": []any{map[string]any{"@type": "type.googleapis.com/google.rpc.ErrorInfo", "reason": "EXPIRED_SYNC_TOKEN"}},
			}})
		}
	case path == "people:createContact" && r.Method == http.MethodPost:
		var p googlePerson
		if err := json.Unmarshal(body, &p); err != nil {
			http.Error(w, "bad body", 400)
			return
		}
		rn := fmt.Sprintf("people/c%d", 100+len(g.people))
		p.ResourceName, p.Etag = rn, "etag-1"
		g.people[rn] = &p
		writeJSON(w, 200, g.person(rn))
	case strings.HasSuffix(path, ":updateContact") && r.Method == http.MethodPatch:
		rn := strings.TrimSuffix(path, ":updateContact")
		cur, ok := g.people[rn]
		if !ok {
			writeJSON(w, 404, map[string]any{"error": map[string]any{"message": "not found", "status": "NOT_FOUND"}})
			return
		}
		var p googlePerson
		if err := json.Unmarshal(body, &p); err != nil {
			http.Error(w, "bad body", 400)
			return
		}
		if p.Etag != cur.Etag {
			writeJSON(w, 400, map[string]any{"error": map[string]any{"code": 400,
				"message": "Request person.etag is different than the current person.etag. Clear local cache and get the latest person.", "status": "FAILED_PRECONDITION"}})
			return
		}
		for _, f := range strings.Split(q.Get("updatePersonFields"), ",") {
			switch f {
			case "names":
				cur.Names = p.Names
			case "nicknames":
				cur.Nicknames = p.Nicknames
			case "phoneNumbers":
				cur.PhoneNumbers = p.PhoneNumbers
			case "emailAddresses":
				cur.EmailAddresses = p.EmailAddresses
			case "organizations":
				cur.Organizations = p.Organizations
			case "birthdays":
				cur.Birthdays = p.Birthdays
			case "addresses":
				cur.Addresses = p.Addresses
			default:
				g.t.Errorf("unexpected updatePersonFields entry %q", f)
			}
		}
		g.bumpEtag(rn)
		writeJSON(w, 200, g.person(rn))
	case path == starredGroup+"/members:modify" && r.Method == http.MethodPost:
		g.modifyCalls++
		var req struct {
			Add    []string `json:"resourceNamesToAdd"`
			Remove []string `json:"resourceNamesToRemove"`
		}
		_ = json.Unmarshal(body, &req)
		for _, rn := range req.Add {
			g.starred[rn] = true
			g.bumpEtag(rn)
		}
		for _, rn := range req.Remove {
			delete(g.starred, rn)
			g.bumpEtag(rn)
		}
		writeJSON(w, 200, map[string]any{})
	case strings.HasPrefix(path, "people/") && r.Method == http.MethodGet:
		if _, ok := g.people[path]; !ok {
			writeJSON(w, 404, map[string]any{"error": map[string]any{"message": "not found", "status": "NOT_FOUND"}})
			return
		}
		writeJSON(w, 200, g.person(path))
	default:
		http.NotFound(w, r)
	}
}

// ---- JMAP ----

type jmapMsg struct {
	id       string
	received time.Time
	inbox    bool
	subject  string
}

type fakeJMAP struct {
	mu       sync.Mutex
	t        *testing.T
	emails   map[string]*jmapMsg
	log      []string // created ids in order; state N covers log[:N]
	minState int
	fail     bool
	apiCalls int
}

func newFakeJMAP(t *testing.T) (*fakeJMAP, *httptest.Server) {
	j := &fakeJMAP{t: t, emails: map[string]*jmapMsg{}}
	srv := httptest.NewServer(j)
	t.Cleanup(srv.Close)
	return j, srv
}

func (j *fakeJMAP) add(received time.Time, inbox bool, subject string) string {
	j.mu.Lock()
	defer j.mu.Unlock()
	id := fmt.Sprintf("e%03d", len(j.log)+1)
	j.emails[id] = &jmapMsg{id: id, received: received, inbox: inbox, subject: subject}
	j.log = append(j.log, id)
	return id
}

func (j *fakeJMAP) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	j.mu.Lock()
	defer j.mu.Unlock()
	user, pass, ok := r.BasicAuth()
	if !ok || user != "jmap@example.com" || pass != "jmap-pass" {
		w.WriteHeader(401)
		return
	}
	switch r.URL.Path {
	case "/.well-known/jmap", "/session":
		writeJSON(w, 200, map[string]any{
			"apiUrl":          "/api/",
			"primaryAccounts": map[string]string{jmapMailCap: "acc1"},
		})
	case "/api/":
		j.apiCalls++
		if j.fail {
			w.WriteHeader(503)
			return
		}
		var req struct {
			MethodCalls [][]json.RawMessage `json:"methodCalls"`
		}
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &req); err != nil {
			w.WriteHeader(400)
			return
		}
		results := map[string]map[string]any{}
		var responses []any
		for _, call := range req.MethodCalls {
			var name, id string
			var args map[string]any
			_ = json.Unmarshal(call[0], &name)
			_ = json.Unmarshal(call[1], &args)
			_ = json.Unmarshal(call[2], &id)
			respName, resp := j.method(name, args, results)
			results[id] = resp
			responses = append(responses, []any{respName, resp, id})
		}
		writeJSON(w, 200, map[string]any{"methodResponses": responses, "sessionState": "x"})
	default:
		http.NotFound(w, r)
	}
}

func (j *fakeJMAP) state(n int) string { return fmt.Sprintf("s%d", n) }

func (j *fakeJMAP) method(name string, args map[string]any, results map[string]map[string]any) (string, map[string]any) {
	switch name {
	case "Mailbox/query":
		return name, map[string]any{"accountId": "acc1", "ids": []string{"mb-inbox"}}
	case "Email/changes":
		since, err := strconv.Atoi(strings.TrimPrefix(args["sinceState"].(string), "s"))
		if err != nil || since < j.minState || since > len(j.log) {
			return "error", map[string]any{"type": "cannotCalculateChanges"}
		}
		maxChanges := len(j.log)
		if v, ok := args["maxChanges"].(float64); ok {
			maxChanges = int(v)
		}
		end := min(since+maxChanges, len(j.log))
		created := append([]string{}, j.log[since:end]...)
		return name, map[string]any{"oldState": j.state(since), "newState": j.state(end), "hasMoreChanges": end < len(j.log),
			"created": created, "updated": []string{}, "destroyed": []string{}}
	case "Email/query":
		filter := args["filter"].(map[string]any)
		after, _ := time.Parse(time.RFC3339, filter["after"].(string))
		if filter["inMailbox"] != "mb-inbox" {
			j.t.Errorf("Email/query inMailbox = %v", filter["inMailbox"])
		}
		var list []*jmapMsg
		for _, e := range j.emails {
			if e.inbox && e.received.After(after) {
				list = append(list, e)
			}
		}
		slices.SortFunc(list, func(a, b *jmapMsg) int {
			if c := a.received.Compare(b.received); c != 0 {
				return c
			}
			return strings.Compare(a.id, b.id)
		})
		limit := int(args["limit"].(float64))
		if len(list) > limit {
			list = list[:limit]
		}
		ids := []string{}
		for _, e := range list {
			ids = append(ids, e.id)
		}
		return name, map[string]any{"ids": ids, "queryState": "q", "position": 0}
	case "Email/get":
		var ids []string
		if ref, ok := args["#ids"].(map[string]any); ok {
			res := results[ref["resultOf"].(string)]
			key := strings.TrimPrefix(ref["path"].(string), "/")
			if v, ok := res[key].([]string); ok {
				ids = v
			}
		} else if raw, ok := args["ids"].([]any); ok {
			for _, v := range raw {
				ids = append(ids, v.(string))
			}
		}
		list := []any{}
		for _, id := range ids {
			e, ok := j.emails[id]
			if !ok {
				continue
			}
			mailboxes := map[string]bool{"mb-sent": true}
			if e.inbox {
				mailboxes = map[string]bool{"mb-inbox": true}
			}
			list = append(list, map[string]any{
				"id": e.id, "threadId": "T" + e.id, "mailboxIds": mailboxes, "messageId": []string{e.id + "@jmap.example"},
				"from": []any{map[string]any{"name": "Carol", "email": "carol@example.org"}}, "to": []any{map[string]any{"name": nil, "email": "jmap@example.com"}}, "cc": nil,
				"subject": e.subject, "sentAt": e.received.Add(-time.Minute).Format(time.RFC3339), "receivedAt": e.received.UTC().Format(time.RFC3339),
				"preview": "preview of " + e.subject,
			})
		}
		return name, map[string]any{"accountId": "acc1", "state": j.state(len(j.log)), "list": list, "notFound": []string{}}
	}
	return "error", map[string]any{"type": "unknownMethod"}
}

// ---- IMAP ----

// uvBackend wraps the go-imap memory backend so tests can change INBOX's
// UIDVALIDITY.
type uvBackend struct {
	be *memory.Backend
	uv *atomic.Uint32
}

func (b uvBackend) Login(ci *imap.ConnInfo, username, password string) (backend.User, error) {
	u, err := b.be.Login(ci, username, password)
	if err != nil {
		return nil, err
	}
	return uvUser{User: u, uv: b.uv}, nil
}

type uvUser struct {
	backend.User
	uv *atomic.Uint32
}

func (u uvUser) GetMailbox(name string) (backend.Mailbox, error) {
	mb, err := u.User.GetMailbox(name)
	if err != nil {
		return nil, err
	}
	return uvMailbox{Mailbox: mb, uv: u.uv}, nil
}

type uvMailbox struct {
	backend.Mailbox
	uv *atomic.Uint32
}

func (m uvMailbox) Status(items []imap.StatusItem) (*imap.MailboxStatus, error) {
	st, err := m.Mailbox.Status(items)
	if st != nil && st.UidValidity != 0 {
		st.UidValidity = m.uv.Load()
	}
	return st, err
}

type fakeIMAP struct {
	mu      sync.Mutex
	inbox   *memory.Mailbox
	uv      atomic.Uint32
	nextUID uint32
	addr    *net.TCPAddr
	tlsCfg  *tls.Config
}

func newFakeIMAP(t *testing.T) *fakeIMAP {
	t.Helper()
	be := memory.New()
	user, err := be.Login(nil, "username", "password")
	if err != nil {
		t.Fatal(err)
	}
	mb, err := user.GetMailbox("INBOX")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeIMAP{inbox: mb.(*memory.Mailbox), nextUID: 10}
	f.inbox.Messages = nil
	f.uv.Store(7)
	cert, pool := selfSignedCert(t)
	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	s := server.New(uvBackend{be: be, uv: &f.uv})
	s.AllowInsecureAuth = true
	s.ErrorLog = imapLogger{}
	go func() { _ = s.Serve(listener) }()
	t.Cleanup(func() { _ = s.Close() })
	f.addr = listener.Addr().(*net.TCPAddr)
	f.tlsCfg = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	return f
}

// add appends a message; body is the full RFC 5322 text after the headers
// built from subject and received.
func (f *fakeIMAP) add(received time.Time, subject, mime string) uint32 {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextUID++
	if mime == "" {
		mime = "Content-Type: text/plain; charset=utf-8\r\n\r\nPlain body for " + subject + "\r\n"
	}
	body := "From: \"Dave\" <dave@example.net>\r\n" +
		"To: user@example.net\r\n" +
		"Cc: =?utf-8?q?J=C3=BCrgen?= <juergen@example.net>\r\n" +
		"Subject: " + subject + "\r\n" +
		"Date: " + received.Add(-2*time.Minute).Format(time.RFC1123Z) + "\r\n" +
		"Message-ID: <uid" + strconv.Itoa(int(f.nextUID)) + "@example.net>\r\n" +
		"MIME-Version: 1.0\r\n" + mime
	f.inbox.Messages = append(f.inbox.Messages, &memory.Message{Uid: f.nextUID, Date: received, Size: uint32(len(body)), Body: []byte(body)})
	return f.nextUID
}

func (f *fakeIMAP) account(alias string) config.MCPMailboxAccount {
	return config.MCPMailboxAccount{Alias: alias, Provider: "imap", Email: "user@example.net", Username: "username", Password: "password",
		Host: f.addr.IP.String(), Port: f.addr.Port}
}

func selfSignedCert(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "imap test"},
		NotBefore:    time.Unix(0, 0),
		NotAfter:     time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC),
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(parsed)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pool
}
