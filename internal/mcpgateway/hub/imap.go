package hub

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/client"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	log "github.com/sirupsen/logrus"
)

const defaultIMAPPort = 993

// imapSource reads new INBOX messages of an IMAP mailbox over TLS.
type imapSource struct {
	h   *hub
	acc config.MCPMailboxAccount
}

func (s *imapSource) accountID() string    { return "mailbox:" + s.acc.Alias }
func (s *imapSource) providerName() string { return "imap" }

// imapConn is a logged-in IMAP connection with INBOX selected read-only.
type imapConn struct {
	c      *client.Client
	status *imap.MailboxStatus
	close  func()
}

// connect dials the server, logs in and examines INBOX. Every step is bound
// to ctx: when ctx ends the connection is closed, which fails any command in
// flight (go-imap v1 has no context support).
func (s *imapSource) connect(ctx context.Context) (*imapConn, error) {
	host := strings.TrimSpace(s.acc.Host)
	if host == "" {
		return nil, errors.New("imap: no host configured")
	}
	port := s.acc.Port
	if port == 0 {
		port = defaultIMAPPort
	}
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	var dialer net.Dialer
	raw, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("imap dial: %w", err)
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if s.h.imapTLS != nil {
		cfg = s.h.imapTLS.Clone()
	}
	if cfg.ServerName == "" {
		cfg.ServerName = host
	}
	conn := tls.Client(raw, cfg)
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	closeConn := func() {
		stop()
		if errClose := conn.Close(); errClose != nil && !errors.Is(errClose, net.ErrClosed) {
			log.Debugf("mcp hub: close imap connection: %v", errClose)
		}
	}
	if err := conn.HandshakeContext(ctx); err != nil {
		closeConn()
		return nil, fmt.Errorf("imap tls: %w", err)
	}
	c, err := client.New(conn)
	if err != nil {
		closeConn()
		return nil, s.wrap(ctx, "imap greeting", err)
	}
	// The connection is closed without LOGOUT (see close), which go-imap
	// would otherwise report on its standard logger.
	c.ErrorLog = imapLogger{}
	username := s.acc.Username
	if username == "" {
		username = s.acc.Email
	}
	if err := c.Login(username, s.acc.Password); err != nil {
		closeConn()
		return nil, s.wrap(ctx, "imap login", err)
	}
	status, err := c.Select("INBOX", true)
	if err != nil {
		closeConn()
		return nil, s.wrap(ctx, "imap examine INBOX", err)
	}
	return &imapConn{c: c, status: status, close: closeConn}, nil
}

// wrap prefers the context error when ctx ended, since the closed connection
// only yields an opaque I/O error.
func (s *imapSource) wrap(ctx context.Context, op string, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("%s: %w", op, ctxErr)
	}
	return fmt.Errorf("%s: %w", op, err)
}

func (s *imapSource) baseline(ctx context.Context) (position, error) {
	conn, err := s.connect(ctx)
	if err != nil {
		return position{}, err
	}
	defer conn.close()
	uid := uint32(0)
	if conn.status.UidNext > 0 {
		uid = conn.status.UidNext - 1
	} else {
		uids, errSearch := s.searchAbove(ctx, conn, 0)
		if errSearch != nil {
			return position{}, errSearch
		}
		if len(uids) > 0 {
			uid = uids[len(uids)-1]
		}
	}
	return position{UIDValidity: conn.status.UidValidity, UID: uid}, nil
}

// searchAbove returns the UIDs greater than uid in ascending order.
func (s *imapSource) searchAbove(ctx context.Context, conn *imapConn, uid uint32) ([]uint32, error) {
	criteria := imap.NewSearchCriteria()
	criteria.Uid = new(imap.SeqSet)
	criteria.Uid.AddRange(uid+1, 0)
	uids, err := conn.c.UidSearch(criteria)
	if err != nil {
		return nil, s.wrap(ctx, "imap uid search", err)
	}
	// "n:*" also matches the highest UID when it is below n.
	uids = slices.DeleteFunc(uids, func(u uint32) bool { return u <= uid })
	slices.Sort(uids)
	return uids, nil
}

func (s *imapSource) changes(ctx context.Context, pos position, limit int) (*fetchResult, error) {
	if pos.UIDValidity == 0 {
		return nil, errPositionInvalid
	}
	conn, err := s.connect(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.close()
	if conn.status.UidValidity != pos.UIDValidity {
		return nil, errPositionInvalid
	}
	uids, err := s.searchAbove(ctx, conn, pos.UID)
	if err != nil {
		return nil, err
	}
	res := &fetchResult{start: pos, final: pos}
	if len(uids) > 0 {
		res.final.UID = uids[len(uids)-1]
	}
	if len(uids) > limit {
		uids = uids[:limit]
		res.more = true
	}
	msgs, err := s.fetch(ctx, conn, uids)
	if err != nil {
		return nil, err
	}
	for _, uid := range uids {
		m, ok := msgs[uid]
		if !ok {
			continue // expunged meanwhile
		}
		res.units = append(res.units, mailUnit{msgs: []MailMessage{m}, after: position{UIDValidity: pos.UIDValidity, UID: uid}})
	}
	return res, nil
}

func (s *imapSource) recoverSince(ctx context.Context, pos position, since time.Time, skip map[string]bool, limit int) ([]MailMessage, bool, error) {
	conn, err := s.connect(ctx)
	if err != nil {
		return nil, false, err
	}
	defer conn.close()
	if conn.status.UidValidity != pos.UIDValidity {
		return nil, false, errPositionInvalid
	}
	criteria := imap.NewSearchCriteria()
	// SINCE compares dates in the server's time zone; a day of slack covers
	// any zone, the exact filter below uses INTERNALDATE.
	criteria.Since = since.Add(-24 * time.Hour)
	uids, err := conn.c.UidSearch(criteria)
	if err != nil {
		return nil, false, s.wrap(ctx, "imap search", err)
	}
	type candidate struct {
		uid  uint32
		date time.Time
	}
	var candidates []candidate
	if len(uids) > 0 {
		set := new(imap.SeqSet)
		set.AddNum(uids...)
		err := s.fetchEach(ctx, conn, set, []imap.FetchItem{imap.FetchUid, imap.FetchInternalDate}, func(m *imap.Message) {
			id := s.messageID(pos.UIDValidity, m.Uid)
			if m.InternalDate.Before(since) || (m.InternalDate.Equal(since) && skip[id]) {
				return
			}
			candidates = append(candidates, candidate{uid: m.Uid, date: m.InternalDate})
		})
		if err != nil {
			return nil, false, err
		}
	}
	slices.SortFunc(candidates, func(a, b candidate) int {
		if c := a.date.Compare(b.date); c != 0 {
			return c
		}
		return int(a.uid) - int(b.uid)
	})
	more := len(candidates) > limit
	if more {
		candidates = candidates[:limit]
	}
	want := make([]uint32, 0, len(candidates))
	for _, c := range candidates {
		want = append(want, c.uid)
	}
	fetched, err := s.fetch(ctx, conn, want)
	if err != nil {
		return nil, false, err
	}
	msgs := make([]MailMessage, 0, len(want))
	for _, uid := range want {
		if m, ok := fetched[uid]; ok {
			msgs = append(msgs, m)
		}
	}
	return msgs, more, nil
}

func (s *imapSource) messageID(uidValidity, uid uint32) string {
	return strconv.FormatUint(uint64(uidValidity), 10) + ":" + strconv.FormatUint(uint64(uid), 10)
}

// fetchEach runs UID FETCH and calls f for every message.
func (s *imapSource) fetchEach(ctx context.Context, conn *imapConn, set *imap.SeqSet, items []imap.FetchItem, f func(*imap.Message)) error {
	ch := make(chan *imap.Message, 16)
	done := make(chan error, 1)
	go func() { done <- conn.c.UidFetch(set, items, ch) }()
	for m := range ch {
		f(m)
	}
	if err := <-done; err != nil {
		return s.wrap(ctx, "imap uid fetch", err)
	}
	return nil
}

// snippetPart is the body part a snippet is read from.
type snippetPart struct {
	section  *imap.BodySectionName
	encoding string
	charset  string
	subtype  string
}

// fetch loads envelope, internal date and a snippet for uids.
func (s *imapSource) fetch(ctx context.Context, conn *imapConn, uids []uint32) (map[uint32]MailMessage, error) {
	out := make(map[uint32]MailMessage, len(uids))
	if len(uids) == 0 {
		return out, nil
	}
	uidValidity := conn.status.UidValidity
	set := new(imap.SeqSet)
	set.AddNum(uids...)
	parts := map[uint32]snippetPart{}
	items := []imap.FetchItem{imap.FetchUid, imap.FetchEnvelope, imap.FetchInternalDate, imap.FetchBodyStructure}
	err := s.fetchEach(ctx, conn, set, items, func(m *imap.Message) {
		if m.Uid == 0 {
			return
		}
		msg := newMailMessage(s.accountID(), s.messageID(uidValidity, m.Uid), m.InternalDate.UTC())
		if env := m.Envelope; env != nil {
			msg.Subject = cleanSubject(env.Subject)
			msg.MessageID = cleanText(env.MessageId, 998)
			if !env.Date.IsZero() {
				msg.Date = formatOutputTime(env.Date)
			}
			msg.From = imapAddresses(env.From)
			msg.To = imapAddresses(env.To)
			msg.Cc = imapAddresses(env.Cc)
		}
		out[m.Uid] = msg
		if part, ok := pickSnippetPart(m.BodyStructure); ok {
			parts[m.Uid] = part
		}
	})
	if err != nil {
		return nil, err
	}

	// Fetch the start of each message's text part, one command per distinct
	// part path (usually one or two).
	groups := map[string][]uint32{}
	for uid, part := range parts {
		key := string(part.section.FetchItem())
		groups[key] = append(groups[key], uid)
	}
	for _, group := range groups {
		section := parts[group[0]].section
		set := new(imap.SeqSet)
		set.AddNum(group...)
		err := s.fetchEach(ctx, conn, set, []imap.FetchItem{imap.FetchUid, section.FetchItem()}, func(m *imap.Message) {
			part, ok := parts[m.Uid]
			msg, okMsg := out[m.Uid]
			if !ok || !okMsg {
				return
			}
			body := m.GetBody(part.section)
			if body == nil {
				return
			}
			raw, errRead := io.ReadAll(io.LimitReader(body, snippetSourceBytes))
			if errRead != nil {
				return
			}
			msg.Snippet = bodySnippet(raw, part.encoding, part.charset, part.subtype)
			out[m.Uid] = msg
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// pickSnippetPart finds the first text/plain part, else the first text/html
// part, that is not an attachment.
func pickSnippetPart(bs *imap.BodyStructure) (snippetPart, bool) {
	if bs == nil {
		return snippetPart{}, false
	}
	var plain, htmlPart *snippetPart
	bs.Walk(func(path []int, part *imap.BodyStructure) bool {
		mimeType := strings.ToLower(part.MIMEType)
		if mimeType == "message" {
			return false // do not look into attached messages
		}
		if mimeType != "text" || strings.EqualFold(part.Disposition, "attachment") {
			return true
		}
		sub := strings.ToLower(part.MIMESubType)
		if sub != "plain" && sub != "html" {
			return true
		}
		p := &snippetPart{
			section: &imap.BodySectionName{
				BodyPartName: imap.BodyPartName{Path: append([]int(nil), path...)},
				Peek:         true,
				Partial:      []int{0, snippetSourceBytes},
			},
			encoding: part.Encoding,
			charset:  part.Params["charset"],
			subtype:  sub,
		}
		if sub == "plain" && plain == nil {
			plain = p
		}
		if sub == "html" && htmlPart == nil {
			htmlPart = p
		}
		return true
	})
	switch {
	case plain != nil:
		return *plain, true
	case htmlPart != nil:
		return *htmlPart, true
	}
	return snippetPart{}, false
}

// imapLogger sends go-imap's internal messages to logrus at debug level.
type imapLogger struct{}

func (imapLogger) Printf(format string, v ...any) { log.Debugf("mcp hub: imap: "+format, v...) }
func (imapLogger) Println(v ...any)               { log.Debug(append([]any{"mcp hub: imap: "}, v...)...) }

func imapAddresses(list []*imap.Address) []MailAddress {
	out := []MailAddress{}
	for _, a := range list {
		if len(out) >= maxAddresses {
			break
		}
		if a == nil || a.MailboxName == "" {
			continue // group syntax markers
		}
		address := a.MailboxName
		if a.HostName != "" {
			address += "@" + a.HostName
		}
		if addr, ok := newAddress(a.PersonalName, address); ok {
			out = append(out, addr)
		}
	}
	return out
}
