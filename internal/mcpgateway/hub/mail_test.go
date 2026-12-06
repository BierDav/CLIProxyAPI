package hub

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

const (
	gmailID = "gmail:me@example.com"
	jmapID  = "mailbox:work"
	imapID  = "mailbox:uni"
)

type mailEnv struct {
	h      *hub
	clock  *fakeClock
	google *fakeGoogle
	jmap   *fakeJMAP
	imap   *fakeIMAP
}

// newMailEnv links the accounts named in which ("gmail", "jmap", "imap").
func newMailEnv(t *testing.T, which ...string) *mailEnv {
	t.Helper()
	if len(which) == 0 {
		which = []string{"gmail", "jmap", "imap"}
	}
	e := &mailEnv{clock: &fakeClock{t: testNow}}
	g, gsrv := newFakeGoogle(t)
	j, jsrv := newFakeJMAP(t)
	e.google, e.jmap = g, j
	var accounts Accounts
	opts := Options{Now: e.clock.Now, GoogleTokenURL: gsrv.URL + "/token", GmailBaseURL: gsrv.URL, PeopleBaseURL: gsrv.URL}
	for _, w := range which {
		switch w {
		case "gmail":
			accounts.Google = &GoogleAccount{Email: "Me@Example.com", RefreshToken: "refresh-1", ClientID: "client-id", ClientSecret: "client-secret"}
		case "jmap":
			accounts.Mailboxes = append(accounts.Mailboxes, config.MCPMailboxAccount{Alias: "work", Provider: "jmap", Email: "jmap@example.com", Password: "jmap-pass", SessionURL: jsrv.URL + "/session"})
		case "imap":
			e.imap = newFakeIMAP(t)
			accounts.Mailboxes = append(accounts.Mailboxes, e.imap.account("uni"))
			opts.IMAPTLSConfig = e.imap.tlsCfg
		}
	}
	e.h = newHub(accounts, opts)
	return e
}

func (e *mailEnv) call(t *testing.T, cursor string, maxMessages int) MailChangesOutput {
	t.Helper()
	out, err := e.h.mailChanges(context.Background(), MailChangesInput{Cursor: cursor, MaxMessages: maxMessages})
	if err != nil {
		t.Fatalf("mailChanges: %v", err)
	}
	return out
}

func statusOf(t *testing.T, out MailChangesOutput, account string) MailAccountStatus {
	t.Helper()
	for _, a := range out.Accounts {
		if a.Account == account {
			return a
		}
	}
	t.Fatalf("account %s missing in %+v", account, out.Accounts)
	return MailAccountStatus{}
}

func cursorPositions(t *testing.T, cursor string) map[string]json.RawMessage {
	t.Helper()
	m, err := decodeCursor(cursor)
	if err != nil {
		t.Fatalf("decodeCursor: %v", err)
	}
	return m
}

func cursorPosition(t *testing.T, cursor, account string) position {
	t.Helper()
	raw, ok := cursorPositions(t, cursor)[account]
	if !ok {
		t.Fatalf("cursor has no position for %s", account)
	}
	var p position
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatal(err)
	}
	return p
}

func subjects(msgs []MailMessage) []string {
	out := []string{}
	for _, m := range msgs {
		out = append(out, m.Subject)
	}
	return out
}

func at(minutes int) time.Time { return testNow.Add(time.Duration(minutes) * time.Minute) }

func TestMailBaseline(t *testing.T) {
	e := newMailEnv(t)
	e.google.addMail(at(-10), true, "old gmail")
	e.jmap.add(at(-10), true, "old jmap")
	uid := e.imap.add(at(-10), "old imap", "")

	out := e.call(t, "", 0)
	if len(out.Messages) != 0 || out.HasMore {
		t.Fatalf("baseline returned messages %v has_more %v", subjects(out.Messages), out.HasMore)
	}
	wantProviders := map[string]string{gmailID: "gmail", jmapID: "jmap", imapID: "imap"}
	if len(out.Accounts) != 3 {
		t.Fatalf("accounts = %+v", out.Accounts)
	}
	for id, provider := range wantProviders {
		st := statusOf(t, out, id)
		if st.Status != statusBaseline || st.Provider != provider || st.Error != "" {
			t.Errorf("%s status = %+v", id, st)
		}
		if p := cursorPosition(t, out.Cursor, id); p.LastSeen != formatTime(testNow) {
			t.Errorf("%s last_seen = %q", id, p.LastSeen)
		}
	}
	if p := cursorPosition(t, out.Cursor, gmailID); p.HistoryID != strconv.FormatUint(e.google.historyID, 10) {
		t.Errorf("gmail position = %+v", p)
	}
	if p := cursorPosition(t, out.Cursor, jmapID); p.State != "s1" {
		t.Errorf("jmap position = %+v", p)
	}
	if p := cursorPosition(t, out.Cursor, imapID); p.UIDValidity != 7 || p.UID != uid {
		t.Errorf("imap position = %+v, want uid %d", p, uid)
	}

	// Nothing new: every account is ok and nothing is returned.
	out = e.call(t, out.Cursor, 0)
	if len(out.Messages) != 0 || out.HasMore {
		t.Fatalf("second call returned %v", subjects(out.Messages))
	}
	for id := range wantProviders {
		if st := statusOf(t, out, id); st.Status != statusOK {
			t.Errorf("%s status = %+v", id, st)
		}
	}
}

func TestMailChanges(t *testing.T) {
	e := newMailEnv(t)
	cursor := e.call(t, "", 0).Cursor

	g1 := e.google.addMail(at(1), true, "gmail one")
	e.google.addMail(at(2), false, "gmail sent")
	e.jmap.add(at(3), true, "jmap one")
	e.jmap.add(at(4), false, "jmap sent")
	html := "Content-Type: multipart/alternative; boundary=b1\r\n\r\n--b1\r\n" +
		"Content-Type: text/html; charset=iso-8859-1\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n" +
		"<html><head><style>p{}</style></head><body><p>Gr=FC=DFe aus <b>Linz</b></p></body></html>\r\n--b1--\r\n"
	uid := e.imap.add(at(5), "imap one", html)
	e.google.addMail(at(6), true, "gmail two")

	out := e.call(t, cursor, 0)
	if got, want := subjects(out.Messages), []string{"gmail one", "jmap one", "imap one", "gmail two"}; !slices.Equal(got, want) {
		t.Fatalf("subjects = %v, want %v", got, want)
	}
	if out.HasMore {
		t.Error("has_more = true")
	}
	for _, id := range []string{gmailID, jmapID, imapID} {
		if st := statusOf(t, out, id); st.Status != statusOK {
			t.Errorf("%s status = %+v", id, st)
		}
	}

	gm := out.Messages[0]
	if gm.Account != gmailID || gm.ID != g1 || gm.ThreadID != "t"+g1 || gm.MessageID != "<"+g1+"@example.com>" || gm.Mailbox != "INBOX" {
		t.Errorf("gmail ids = %+v", gm)
	}
	if len(gm.From) != 1 || gm.From[0] != (MailAddress{Name: "Alice Example", Address: "alice@example.com"}) {
		t.Errorf("gmail from = %+v", gm.From)
	}
	if len(gm.To) != 2 || gm.To[1].Address != "bob@example.com" || len(gm.Cc) != 0 {
		t.Errorf("gmail to/cc = %+v %+v", gm.To, gm.Cc)
	}
	if gm.Snippet != "Hello & welcome gmail one" || gm.ReceivedAt != "2026-12-06T12:01:00Z" || gm.Date != "2026-12-06T12:01:00Z" {
		t.Errorf("gmail snippet/dates = %q %q %q", gm.Snippet, gm.ReceivedAt, gm.Date)
	}

	jm := out.Messages[1]
	if jm.Account != jmapID || jm.ID != "e001" || jm.ThreadID != "Te001" || jm.MessageID != "<e001@jmap.example>" ||
		jm.Snippet != "preview of jmap one" || jm.Date != "2026-12-06T12:02:00Z" || jm.ReceivedAt != "2026-12-06T12:03:00Z" {
		t.Errorf("jmap message = %+v", jm)
	}
	if len(jm.From) != 1 || jm.From[0].Name != "Carol" || len(jm.To) != 1 || jm.To[0].Name != "" {
		t.Errorf("jmap addresses = %+v %+v", jm.From, jm.To)
	}

	im := out.Messages[2]
	if im.Account != imapID || im.ID != "7:"+strconv.Itoa(int(uid)) || im.MessageID != "<uid"+strconv.Itoa(int(uid))+"@example.net>" {
		t.Errorf("imap ids = %+v", im)
	}
	if len(im.Cc) != 1 || im.Cc[0].Name != "Jürgen" || im.From[0].Address != "dave@example.net" {
		t.Errorf("imap addresses = %+v %+v", im.From, im.Cc)
	}
	if im.Snippet != "Grüße aus Linz" || im.Date != "2026-12-06T12:03:00Z" || im.ReceivedAt != "2026-12-06T12:05:00Z" {
		t.Errorf("imap snippet/dates = %q %q %q", im.Snippet, im.Date, im.ReceivedAt)
	}

	if p := cursorPosition(t, out.Cursor, gmailID); p.HistoryID != strconv.FormatUint(e.google.historyID, 10) || p.LastSeen != formatTime(at(6)) {
		t.Errorf("gmail position = %+v", p)
	}
	if p := cursorPosition(t, out.Cursor, jmapID); p.State != "s2" {
		t.Errorf("jmap position = %+v", p)
	}
	if p := cursorPosition(t, out.Cursor, imapID); p.UID != uid || p.LastSeen != formatTime(at(5)) {
		t.Errorf("imap position = %+v", p)
	}

	out = e.call(t, out.Cursor, 0)
	if len(out.Messages) != 0 || out.HasMore {
		t.Fatalf("repeat call returned %v", subjects(out.Messages))
	}
}

func TestMailPaging(t *testing.T) {
	e := newMailEnv(t, "gmail", "imap")
	cursor := e.call(t, "", 0).Cursor
	g1 := e.google.addMail(at(1), true, "g1")
	firstRecord := e.google.historyID - 3
	e.google.addMail(at(3), true, "g3")
	e.google.addMail(at(5), true, "g5")
	u2 := e.imap.add(at(2), "i2", "")
	u4 := e.imap.add(at(4), "i4", "")
	e.google.pageSize = 1 // one history record per page

	tests := []struct {
		want    []string
		hasMore bool
	}{
		{[]string{"g1", "i2"}, true},
		{[]string{"g3", "i4"}, true},
		{[]string{"g5"}, false},
		{[]string{}, false},
	}
	for i, tc := range tests {
		out := e.call(t, cursor, 2)
		if got := subjects(out.Messages); !slices.Equal(got, tc.want) || out.HasMore != tc.hasMore {
			t.Fatalf("page %d: got %v has_more %v, want %v %v", i, got, out.HasMore, tc.want, tc.hasMore)
		}
		gp, ip := cursorPosition(t, out.Cursor, gmailID), cursorPosition(t, out.Cursor, imapID)
		switch i {
		case 0:
			// Positioned exactly after the returned messages.
			if gp.HistoryID != strconv.FormatUint(firstRecord, 10) || ip.UID != u2 {
				t.Errorf("page 0 positions = %+v %+v (g1=%s)", gp, ip, g1)
			}
			if gp.LastSeen != formatTime(at(1)) || ip.LastSeen != formatTime(at(2)) {
				t.Errorf("page 0 last_seen = %s %s", gp.LastSeen, ip.LastSeen)
			}
		case 1:
			if ip.UID != u4 {
				t.Errorf("page 1 imap uid = %d", ip.UID)
			}
		case 2:
			if gp.HistoryID != strconv.FormatUint(e.google.historyID, 10) {
				t.Errorf("page 2 gmail position = %+v, want current history id", gp)
			}
		}
		cursor = out.Cursor
	}
}

func TestMailJMAPPaging(t *testing.T) {
	e := newMailEnv(t, "jmap")
	cursor := e.call(t, "", 0).Cursor
	for i := range 3 {
		e.jmap.add(at(i+1), true, "j"+strconv.Itoa(i+1))
	}
	e.jmap.add(at(9), false, "sent")

	out := e.call(t, cursor, 2)
	if got := subjects(out.Messages); !slices.Equal(got, []string{"j1", "j2"}) || !out.HasMore {
		t.Fatalf("page 1 = %v has_more %v", got, out.HasMore)
	}
	if p := cursorPosition(t, out.Cursor, jmapID); p.State != "s2" {
		t.Errorf("page 1 state = %q, want s2", p.State)
	}
	out = e.call(t, out.Cursor, 2)
	if got := subjects(out.Messages); !slices.Equal(got, []string{"j3"}) || out.HasMore {
		t.Fatalf("page 2 = %v has_more %v", got, out.HasMore)
	}
	if p := cursorPosition(t, out.Cursor, jmapID); p.State != "s4" {
		t.Errorf("page 2 state = %q, want s4", p.State)
	}
}

func TestMailFailingAccountKeepsPosition(t *testing.T) {
	e := newMailEnv(t, "gmail", "jmap")
	cursor := e.call(t, "", 0).Cursor
	before := cursorPositions(t, cursor)[jmapID]

	e.jmap.fail = true
	e.jmap.add(at(1), true, "j1")
	e.google.addMail(at(2), true, "g2")
	out := e.call(t, cursor, 0)
	if got := subjects(out.Messages); !slices.Equal(got, []string{"g2"}) {
		t.Fatalf("subjects = %v", got)
	}
	st := statusOf(t, out, jmapID)
	if st.Status != statusError || !strings.Contains(st.Error, "503") {
		t.Errorf("jmap status = %+v", st)
	}
	if after := cursorPositions(t, out.Cursor)[jmapID]; string(after) != string(before) {
		t.Errorf("jmap position changed: %s -> %s", before, after)
	}

	e.jmap.fail = false
	out = e.call(t, out.Cursor, 0)
	if got := subjects(out.Messages); !slices.Equal(got, []string{"j1"}) {
		t.Fatalf("after recovery subjects = %v", got)
	}
}

func TestMailBaselineFailureLeavesNoPosition(t *testing.T) {
	e := newMailEnv(t, "gmail", "jmap")
	e.jmap.fail = true
	out := e.call(t, "", 0)
	if st := statusOf(t, out, jmapID); st.Status != statusError {
		t.Fatalf("jmap status = %+v", st)
	}
	if _, ok := cursorPositions(t, out.Cursor)[jmapID]; ok {
		t.Fatal("failed baseline wrote a position")
	}
	e.jmap.fail = false
	out = e.call(t, out.Cursor, 0)
	if st := statusOf(t, out, jmapID); st.Status != statusBaseline {
		t.Fatalf("jmap status after fix = %+v", st)
	}
}

func TestMailReset(t *testing.T) {
	tests := []struct {
		name    string
		account string
		// prepare adds mail around the baseline time and invalidates the
		// position; it returns the subjects the reset must return.
		prepare func(e *mailEnv) []string
		check   func(t *testing.T, p position, e *mailEnv)
	}{
		{
			name:    "gmail history expired",
			account: gmailID,
			prepare: func(e *mailEnv) []string {
				e.google.addMail(at(-180), true, "too old")
				e.google.addMail(at(-30), true, "late arrival")
				e.google.addMail(at(10), true, "new")
				e.google.addMail(at(11), false, "sent")
				e.google.minHistory = e.google.historyID // only the current id stays valid
				return []string{"late arrival", "new"}
			},
			check: func(t *testing.T, p position, e *mailEnv) {
				if p.HistoryID != strconv.FormatUint(e.google.historyID, 10) {
					t.Errorf("history id = %q", p.HistoryID)
				}
			},
		},
		{
			name:    "jmap cannotCalculateChanges",
			account: jmapID,
			prepare: func(e *mailEnv) []string {
				e.jmap.add(at(-180), true, "too old")
				e.jmap.add(at(-30), true, "late arrival")
				e.jmap.add(at(10), true, "new")
				e.jmap.minState = len(e.jmap.log)
				return []string{"late arrival", "new"}
			},
			check: func(t *testing.T, p position, e *mailEnv) {
				if p.State != "s"+strconv.Itoa(len(e.jmap.log)) {
					t.Errorf("state = %q", p.State)
				}
			},
		},
		{
			name:    "imap uidvalidity changed",
			account: imapID,
			prepare: func(e *mailEnv) []string {
				e.imap.add(at(-180), "too old", "")
				e.imap.add(at(-30), "late arrival", "")
				e.imap.add(at(10), "new", "")
				e.imap.uv.Store(8)
				return []string{"late arrival", "new"}
			},
			check: func(t *testing.T, p position, e *mailEnv) {
				if p.UIDValidity != 8 || p.UID != e.imap.nextUID {
					t.Errorf("imap position = %+v, want 8/%d", p, e.imap.nextUID)
				}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newMailEnv(t, map[string]string{gmailID: "gmail", jmapID: "jmap", imapID: "imap"}[tc.account])
			cursor := e.call(t, "", 0).Cursor
			want := tc.prepare(e)

			out := e.call(t, cursor, 0)
			if st := statusOf(t, out, tc.account); st.Status != statusReset {
				t.Fatalf("status = %+v", st)
			}
			if got := subjects(out.Messages); !slices.Equal(got, want) || out.HasMore {
				t.Fatalf("subjects = %v has_more %v, want %v", got, out.HasMore, want)
			}
			p := cursorPosition(t, out.Cursor, tc.account)
			if p.RecoverSince != "" || len(p.RecoverIDs) != 0 || p.LastSeen != formatTime(at(10)) {
				t.Errorf("position after reset = %+v", p)
			}
			tc.check(t, p, e)

			// The new baseline works: only later mail is returned.
			out = e.call(t, out.Cursor, 0)
			if st := statusOf(t, out, tc.account); st.Status != statusOK || len(out.Messages) != 0 {
				t.Fatalf("after reset: %+v %v", st, subjects(out.Messages))
			}
		})
	}
}

func TestMailResetPagingWithTies(t *testing.T) {
	e := newMailEnv(t, "jmap")
	cursor := e.call(t, "", 0).Cursor
	e.jmap.add(at(1), true, "a")
	e.jmap.add(at(2), true, "b1")
	e.jmap.add(at(2), true, "b2")
	e.jmap.add(at(3), true, "c")
	e.jmap.minState = len(e.jmap.log)

	var got []string
	statuses := []string{}
	for i := 0; i < 6; i++ {
		out := e.call(t, cursor, 1)
		got = append(got, subjects(out.Messages)...)
		statuses = append(statuses, statusOf(t, out, jmapID).Status)
		cursor = out.Cursor
		if i == 1 {
			p := cursorPosition(t, cursor, jmapID)
			if p.RecoverSince != formatTime(at(2)) || !slices.Equal(p.RecoverIDs, []string{"e002"}) || p.State != "s4" {
				t.Errorf("recovery position = %+v", p)
			}
		}
		if !out.HasMore {
			break
		}
	}
	if !slices.Equal(got, []string{"a", "b1", "b2", "c"}) {
		t.Fatalf("recovered %v", got)
	}
	if statuses[0] != statusReset || statuses[1] != statusOK {
		t.Errorf("statuses = %v", statuses)
	}
	p := cursorPosition(t, cursor, jmapID)
	if p.RecoverSince != "" || p.State != "s4" {
		t.Errorf("final position = %+v", p)
	}
}

func TestMailCursor(t *testing.T) {
	positions := map[string]json.RawMessage{
		"gmail:a@example.com": json.RawMessage(`{"history_id":"5","last_seen":"2026-12-06T12:00:00Z"}`),
		"mailbox:gone":        json.RawMessage(`{"uid_validity":3,"uid":9}`),
	}
	cursor, err := encodeCursor(positions)
	if err != nil {
		t.Fatal(err)
	}
	if strings.ContainsAny(cursor, "+/=") {
		t.Errorf("cursor %q is not unpadded base64url", cursor)
	}
	back, err := decodeCursor(cursor)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range positions {
		if string(back[k]) != string(v) {
			t.Errorf("%s: %s != %s", k, back[k], v)
		}
	}

	for name, bad := range map[string]string{
		"not base64": "!!!",
		"not json":   "bm90IGpzb24",
		"version":    mustCursor(t, `{"v":2,"accounts":{}}`),
	} {
		if _, err := decodeCursor(bad); err == nil || !strings.Contains(err.Error(), "invalid cursor") {
			t.Errorf("%s: err = %v", name, err)
		}
	}

	// Unknown accounts are kept; a linked account missing from the cursor
	// is baselined while the others continue.
	e := newMailEnv(t, "gmail", "jmap")
	first := e.call(t, "", 0)
	known := cursorPositions(t, first.Cursor)
	delete(known, jmapID)
	known["mailbox:gone"] = positions["mailbox:gone"]
	cursor, err = encodeCursor(known)
	if err != nil {
		t.Fatal(err)
	}
	e.google.addMail(at(1), true, "g1")
	out := e.call(t, cursor, 0)
	if statusOf(t, out, gmailID).Status != statusOK || statusOf(t, out, jmapID).Status != statusBaseline {
		t.Errorf("statuses = %+v", out.Accounts)
	}
	if got := subjects(out.Messages); !slices.Equal(got, []string{"g1"}) {
		t.Errorf("subjects = %v", got)
	}
	if string(cursorPositions(t, out.Cursor)["mailbox:gone"]) != string(positions["mailbox:gone"]) {
		t.Error("unknown account position was not kept")
	}

	if _, err := e.h.mailChanges(context.Background(), MailChangesInput{Cursor: "!!!"}); err == nil {
		t.Error("invalid cursor accepted")
	}
	if _, err := e.h.mailChanges(context.Background(), MailChangesInput{MaxMessages: 201}); err == nil {
		t.Error("max_messages 201 accepted")
	}
}

func mustCursor(t *testing.T, doc string) string {
	t.Helper()
	return base64.RawURLEncoding.EncodeToString([]byte(doc))
}

func TestMergeRuns(t *testing.T) {
	msg := func(acc string, minute int) MailMessage {
		return newMailMessage(acc, acc+strconv.Itoa(minute), at(minute))
	}
	unit := func(after string, msgs ...MailMessage) mailUnit {
		return mailUnit{msgs: msgs, after: position{State: after}}
	}
	tests := []struct {
		name      string
		runs      func() []*accountRun
		limit     int
		wantIDs   []string
		wantMore  bool
		positions []string
	}{
		{
			name: "oldest first across accounts",
			runs: func() []*accountRun {
				return []*accountRun{
					{id: "a", res: &fetchResult{start: position{State: "a0"}, units: []mailUnit{unit("a1", msg("a", 1)), unit("a3", msg("a", 3))}, final: position{State: "af"}}},
					{id: "b", res: &fetchResult{start: position{State: "b0"}, units: []mailUnit{unit("b2", msg("b", 2))}, more: true}},
				}
			},
			limit: 2, wantIDs: []string{"a1", "b2"}, wantMore: true, positions: []string{"a1", "b2"},
		},
		{
			name: "oversize first unit is returned whole",
			runs: func() []*accountRun {
				return []*accountRun{
					{id: "a", res: &fetchResult{start: position{State: "a0"}, units: []mailUnit{unit("a2", msg("a", 1), msg("a", 2), msg("a", 3))}, final: position{State: "af"}}},
				}
			},
			limit: 2, wantIDs: []string{"a1", "a2", "a3"}, wantMore: false, positions: []string{"af"},
		},
		{
			name: "unit that does not fit stops the merge",
			runs: func() []*accountRun {
				return []*accountRun{
					{id: "a", res: &fetchResult{start: position{State: "a0"}, units: []mailUnit{unit("a1", msg("a", 1))}, final: position{State: "af"}}},
					{id: "b", res: &fetchResult{start: position{State: "b0"}, units: []mailUnit{unit("b3", msg("b", 2), msg("b", 3))}, final: position{State: "bf"}}},
				}
			},
			limit: 2, wantIDs: []string{"a1"}, wantMore: true, positions: []string{"af", "b0"},
		},
		{
			name: "empty units are taken for free",
			runs: func() []*accountRun {
				return []*accountRun{
					{id: "a", res: &fetchResult{start: position{State: "a0"}, units: []mailUnit{unit("a1"), unit("a2", msg("a", 5))}, more: true}},
					{id: "b", res: &fetchResult{start: position{State: "b0"}, units: []mailUnit{unit("b1", msg("b", 1))}, final: position{State: "bf"}}},
				}
			},
			limit: 1, wantIDs: []string{"b1"}, wantMore: true, positions: []string{"a1", "bf"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			runs := tc.runs()
			msgs, more := mergeRuns(runs, tc.limit)
			var ids []string
			for _, m := range msgs {
				ids = append(ids, m.ID)
			}
			if !slices.Equal(ids, tc.wantIDs) || more != tc.wantMore {
				t.Fatalf("got %v more %v, want %v %v", ids, more, tc.wantIDs, tc.wantMore)
			}
			for i, run := range runs {
				if got := run.position().State; got != tc.positions[i] {
					t.Errorf("run %s position = %s, want %s", run.id, got, tc.positions[i])
				}
			}
		})
	}
}

func TestMergeRunsByteBudget(t *testing.T) {
	big := func(minute int) MailMessage {
		m := newMailMessage("a", "a"+strconv.Itoa(minute), at(minute))
		m.Snippet = strings.Repeat("x", maxMessageBytes/3)
		return m
	}
	var units []mailUnit
	for i := range 5 {
		units = append(units, mailUnit{msgs: []MailMessage{big(i)}, after: position{State: "a" + strconv.Itoa(i)}})
	}
	runs := []*accountRun{{id: "a", res: &fetchResult{start: position{State: "a0"}, units: units, final: position{State: "af"}}}}
	msgs, more := mergeRuns(runs, 200)
	if len(msgs) != 2 || !more || runs[0].position().State != "a1" {
		t.Fatalf("got %d messages, more %v, position %s", len(msgs), more, runs[0].position().State)
	}
}
