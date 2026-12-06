package hub

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

const (
	jmapCoreCap = "urn:ietf:params:jmap:core"
	jmapMailCap = "urn:ietf:params:jmap:mail"
	// jmapMaxChunk caps maxChanges of one Email/changes call; jmapMaxRounds
	// caps Email/changes calls per tool call.
	jmapMaxChunk  = 100
	jmapMaxRounds = 20
)

var jmapEmailProperties = []string{"id", "threadId", "mailboxIds", "messageId", "from", "to", "cc", "subject", "sentAt", "receivedAt", "preview"}

// jmapSource reads new inbox messages of a JMAP mailbox.
type jmapSource struct {
	h   *hub
	acc config.MCPMailboxAccount
}

func (j *jmapSource) accountID() string    { return "mailbox:" + j.acc.Alias }
func (j *jmapSource) providerName() string { return "jmap" }

// jmapSession is the part of the JMAP session resource the hub uses.
type jmapSession struct {
	apiURL    string
	accountID string
}

func (j *jmapSource) username() string {
	if j.acc.Username != "" {
		return j.acc.Username
	}
	return j.acc.Email
}

func (j *jmapSource) sessionURL() (string, error) {
	if j.acc.SessionURL != "" {
		return j.acc.SessionURL, nil
	}
	host := strings.TrimSpace(j.acc.Host)
	if host == "" {
		return "", errors.New("jmap: no host or session URL configured")
	}
	return "https://" + host + "/.well-known/jmap", nil
}

func (j *jmapSource) session(ctx context.Context) (jmapSession, error) {
	sessionURL, err := j.sessionURL()
	if err != nil {
		return jmapSession{}, err
	}
	req, err := newJSONRequest(ctx, http.MethodGet, sessionURL, nil)
	if err != nil {
		return jmapSession{}, err
	}
	req.SetBasicAuth(j.username(), j.acc.Password)
	var resp struct {
		APIURL          string            `json:"apiUrl"`
		PrimaryAccounts map[string]string `json:"primaryAccounts"`
	}
	if err := j.h.doJSON(req, &resp); err != nil {
		return jmapSession{}, fmt.Errorf("jmap session: %w", err)
	}
	accountID := resp.PrimaryAccounts[jmapMailCap]
	if resp.APIURL == "" || accountID == "" {
		return jmapSession{}, errors.New("jmap session: no apiUrl or mail account")
	}
	base, err := url.Parse(sessionURL)
	if err != nil {
		return jmapSession{}, fmt.Errorf("jmap session URL: %w", err)
	}
	api, err := base.Parse(resp.APIURL)
	if err != nil {
		return jmapSession{}, fmt.Errorf("jmap apiUrl: %w", err)
	}
	return jmapSession{apiURL: api.String(), accountID: accountID}, nil
}

// jmapError is a JMAP method-level error.
type jmapError struct {
	Type        string `json:"type"`
	Description string `json:"description"`
}

func (e *jmapError) Error() string {
	if e.Description != "" {
		return "jmap error " + e.Type + ": " + shorten(e.Description, maxErrorText)
	}
	return "jmap error " + e.Type
}

// call sends method calls ([name, args, callId]) and returns the response
// arguments by call id. A method error is returned as *jmapError.
func (j *jmapSource) call(ctx context.Context, s jmapSession, calls ...[]any) (map[string]json.RawMessage, error) {
	body := map[string]any{
		"using":       []string{jmapCoreCap, jmapMailCap},
		"methodCalls": calls,
	}
	req, err := newJSONRequest(ctx, http.MethodPost, s.apiURL, body)
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth(j.username(), j.acc.Password)
	var resp struct {
		MethodResponses [][]json.RawMessage `json:"methodResponses"`
	}
	if err := j.h.doJSON(req, &resp); err != nil {
		return nil, fmt.Errorf("jmap api: %w", err)
	}
	out := map[string]json.RawMessage{}
	for _, r := range resp.MethodResponses {
		if len(r) != 3 {
			continue
		}
		var name, id string
		if json.Unmarshal(r[0], &name) != nil || json.Unmarshal(r[2], &id) != nil {
			continue
		}
		if name == "error" {
			var e jmapError
			if err := json.Unmarshal(r[1], &e); err != nil {
				return nil, fmt.Errorf("jmap api: bad error response")
			}
			return nil, &e
		}
		out[id] = r[1]
	}
	return out, nil
}

func (j *jmapSource) baseline(ctx context.Context) (position, error) {
	s, err := j.session(ctx)
	if err != nil {
		return position{}, err
	}
	res, err := j.call(ctx, s, []any{"Email/get", map[string]any{"accountId": s.accountID, "ids": []string{}}, "g"})
	if err != nil {
		return position{}, err
	}
	var get struct {
		State string `json:"state"`
	}
	if err := json.Unmarshal(res["g"], &get); err != nil || get.State == "" {
		return position{}, errors.New("jmap Email/get: no state")
	}
	return position{State: get.State}, nil
}

// jmapEmail is an Email object with the properties the hub requests.
type jmapEmail struct {
	ID         string          `json:"id"`
	ThreadID   string          `json:"threadId"`
	MailboxIDs map[string]bool `json:"mailboxIds"`
	MessageID  []string        `json:"messageId"`
	From       []jmapAddress   `json:"from"`
	To         []jmapAddress   `json:"to"`
	Cc         []jmapAddress   `json:"cc"`
	Subject    string          `json:"subject"`
	SentAt     string          `json:"sentAt"`
	ReceivedAt string          `json:"receivedAt"`
	Preview    string          `json:"preview"`
}

type jmapAddress struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

func (j *jmapSource) message(e jmapEmail) (MailMessage, bool) {
	received, err := time.Parse(time.RFC3339, e.ReceivedAt)
	if err != nil {
		return MailMessage{}, false
	}
	m := newMailMessage(j.accountID(), e.ID, received.UTC())
	m.ThreadID = e.ThreadID
	if len(e.MessageID) > 0 {
		m.MessageID = "<" + cleanText(e.MessageID[0], 996) + ">"
	}
	m.From = jmapAddresses(e.From)
	m.To = jmapAddresses(e.To)
	m.Cc = jmapAddresses(e.Cc)
	m.Subject = cleanText(e.Subject, subjectRunes)
	if t, errSent := time.Parse(time.RFC3339, e.SentAt); errSent == nil {
		m.Date = formatOutputTime(t)
	}
	m.Snippet = cleanText(e.Preview, snippetRunes)
	return m, true
}

func jmapAddresses(list []jmapAddress) []MailAddress {
	out := []MailAddress{}
	for _, a := range list {
		if len(out) >= maxAddresses {
			break
		}
		if addr, ok := newAddress(a.Name, a.Email); ok {
			out = append(out, addr)
		}
	}
	return out
}

func inboxQuery(s jmapSession) []any {
	return []any{"Mailbox/query", map[string]any{"accountId": s.accountID, "filter": map[string]any{"role": "inbox"}}, "m"}
}

func inboxID(res map[string]json.RawMessage) (string, error) {
	var q struct {
		IDs []string `json:"ids"`
	}
	if err := json.Unmarshal(res["m"], &q); err != nil || len(q.IDs) == 0 {
		return "", errors.New("jmap: no mailbox with role inbox")
	}
	return q.IDs[0], nil
}

func emailGetByRef(s jmapSession, resultOf, name, path string) []any {
	return []any{"Email/get", map[string]any{
		"accountId":  s.accountID,
		"#ids":       map[string]any{"resultOf": resultOf, "name": name, "path": path},
		"properties": jmapEmailProperties,
	}, "g"}
}

func (j *jmapSource) changes(ctx context.Context, pos position, limit int) (*fetchResult, error) {
	if pos.State == "" {
		return nil, errPositionInvalid
	}
	s, err := j.session(ctx)
	if err != nil {
		return nil, err
	}
	res := &fetchResult{start: pos, more: true}
	inbox := ""
	state := pos.State
	count := 0
	for round := 0; round < jmapMaxRounds && count < limit; round++ {
		calls := [][]any{}
		if inbox == "" {
			calls = append(calls, inboxQuery(s))
		}
		chunk := min(max(limit-count, 1), jmapMaxChunk)
		calls = append(calls,
			[]any{"Email/changes", map[string]any{"accountId": s.accountID, "sinceState": state, "maxChanges": chunk}, "c"},
			emailGetByRef(s, "c", "Email/changes", "/created"),
		)
		out, err := j.call(ctx, s, calls...)
		if err != nil {
			var jerr *jmapError
			if errors.As(err, &jerr) && jerr.Type == "cannotCalculateChanges" {
				return nil, errPositionInvalid
			}
			return nil, err
		}
		if inbox == "" {
			if inbox, err = inboxID(out); err != nil {
				return nil, err
			}
		}
		var changes struct {
			NewState       string `json:"newState"`
			HasMoreChanges bool   `json:"hasMoreChanges"`
		}
		if err := json.Unmarshal(out["c"], &changes); err != nil || changes.NewState == "" {
			return nil, errors.New("jmap Email/changes: bad response")
		}
		var get struct {
			List []jmapEmail `json:"list"`
		}
		if err := json.Unmarshal(out["g"], &get); err != nil {
			return nil, errors.New("jmap Email/get: bad response")
		}
		var msgs []MailMessage
		for _, e := range get.List {
			if !e.MailboxIDs[inbox] {
				continue
			}
			if m, ok := j.message(e); ok {
				msgs = append(msgs, m)
			}
		}
		sortByReceived(msgs)
		res.units = appendUnit(res.units, msgs, position{State: changes.NewState})
		count += len(msgs)
		state = changes.NewState
		if !changes.HasMoreChanges {
			res.more = false
			res.final = position{State: state}
			break
		}
	}
	return res, nil
}

func (j *jmapSource) recoverSince(ctx context.Context, _ position, since time.Time, skip map[string]bool, limit int) ([]MailMessage, bool, error) {
	s, err := j.session(ctx)
	if err != nil {
		return nil, false, err
	}
	out, err := j.call(ctx, s, inboxQuery(s))
	if err != nil {
		return nil, false, err
	}
	inbox, err := inboxID(out)
	if err != nil {
		return nil, false, err
	}
	queryLimit := limit + len(skip) + 1
	out, err = j.call(ctx, s,
		[]any{"Email/query", map[string]any{
			"accountId": s.accountID,
			"filter":    map[string]any{"inMailbox": inbox, "after": since.Add(-time.Second).UTC().Format("2006-01-02T15:04:05Z")},
			"sort":      []any{map[string]any{"property": "receivedAt", "isAscending": true}},
			"limit":     queryLimit,
		}, "q"},
		emailGetByRef(s, "q", "Email/query", "/ids"),
	)
	if err != nil {
		return nil, false, err
	}
	var query struct {
		IDs []string `json:"ids"`
	}
	if err := json.Unmarshal(out["q"], &query); err != nil {
		return nil, false, errors.New("jmap Email/query: bad response")
	}
	var get struct {
		List []jmapEmail `json:"list"`
	}
	if err := json.Unmarshal(out["g"], &get); err != nil {
		return nil, false, errors.New("jmap Email/get: bad response")
	}
	var msgs []MailMessage
	for _, e := range get.List {
		m, ok := j.message(e)
		if !ok || m.received.Before(since) || (m.received.Equal(since) && skip[m.ID]) {
			continue
		}
		msgs = append(msgs, m)
	}
	sortByReceived(msgs)
	more := len(query.IDs) >= queryLimit || len(msgs) > limit
	if len(msgs) > limit {
		msgs = msgs[:limit]
	}
	return msgs, more, nil
}
