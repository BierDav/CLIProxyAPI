package hub

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/mail"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"time"
)

const (
	// gmailHistoryPages caps history pages read per call.
	gmailHistoryPages = 20
	// gmailRecoveryPages caps messages.list pages (500 ids each) read by a
	// reset recovery.
	gmailRecoveryPages = 10
	// gmailFetchConcurrency bounds parallel messages.get calls per account.
	gmailFetchConcurrency = 8
)

// gmailSource reads new inbox messages of the linked Google account.
type gmailSource struct {
	h     *hub
	email string
}

func (g *gmailSource) accountID() string    { return "gmail:" + g.email }
func (g *gmailSource) providerName() string { return "gmail" }

func (g *gmailSource) api(path string, query url.Values) string {
	u := g.h.gmailURL + "/gmail/v1/users/me/" + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	return u
}

func (g *gmailSource) baseline(ctx context.Context) (position, error) {
	var profile struct {
		HistoryID string `json:"historyId"`
	}
	if err := g.h.googleGet(ctx, g.api("profile", nil), &profile); err != nil {
		return position{}, fmt.Errorf("gmail profile: %w", err)
	}
	if profile.HistoryID == "" {
		return position{}, errors.New("gmail profile: no historyId")
	}
	return position{HistoryID: profile.HistoryID}, nil
}

type gmailRecord struct {
	id       string
	messages []string
}

func (g *gmailSource) changes(ctx context.Context, pos position, limit int) (*fetchResult, error) {
	start, err := strconv.ParseUint(pos.HistoryID, 10, 64)
	if err != nil {
		return nil, errPositionInvalid
	}
	var records []gmailRecord
	seen := map[string]bool{}
	count := 0
	more := false
	done := false
	latest := pos.HistoryID
	pageToken := ""
pages:
	for page := 0; page < gmailHistoryPages; page++ {
		query := url.Values{
			"startHistoryId": {pos.HistoryID},
			"historyTypes":   {"messageAdded"},
			"labelId":        {"INBOX"},
			"maxResults":     {"500"},
		}
		if pageToken != "" {
			query.Set("pageToken", pageToken)
		}
		var resp struct {
			History []struct {
				ID            string `json:"id"`
				MessagesAdded []struct {
					Message struct {
						ID       string   `json:"id"`
						LabelIDs []string `json:"labelIds"`
					} `json:"message"`
				} `json:"messagesAdded"`
			} `json:"history"`
			NextPageToken string `json:"nextPageToken"`
			HistoryID     string `json:"historyId"`
		}
		if err := g.h.googleGet(ctx, g.api("history", query), &resp); err != nil {
			if status, _ := googleStatus(err); status == http.StatusNotFound {
				return nil, errPositionInvalid
			}
			return nil, fmt.Errorf("gmail history: %w", err)
		}
		for _, rec := range resp.History {
			if count >= limit {
				more = true
				break pages
			}
			id, errID := strconv.ParseUint(rec.ID, 10, 64)
			if errID != nil || id <= start {
				continue
			}
			r := gmailRecord{id: rec.ID}
			for _, added := range rec.MessagesAdded {
				m := added.Message
				if m.ID == "" || seen[m.ID] || !slices.Contains(m.LabelIDs, "INBOX") {
					continue
				}
				seen[m.ID] = true
				r.messages = append(r.messages, m.ID)
			}
			records = append(records, r)
			count += len(r.messages)
		}
		if resp.HistoryID != "" {
			latest = resp.HistoryID
		}
		if resp.NextPageToken == "" {
			done = true
			break
		}
		pageToken = resp.NextPageToken
	}
	if !done {
		more = true
	}

	var ids []string
	for _, r := range records {
		ids = append(ids, r.messages...)
	}
	fetched, err := g.fetchMessages(ctx, ids)
	if err != nil {
		return nil, err
	}
	res := &fetchResult{start: pos, more: more, final: position{HistoryID: latest}}
	for _, r := range records {
		var msgs []MailMessage
		for _, id := range r.messages {
			if m, ok := fetched[id]; ok {
				msgs = append(msgs, m)
			}
		}
		sortByReceived(msgs)
		res.units = appendUnit(res.units, msgs, position{HistoryID: r.id})
	}
	return res, nil
}

func (g *gmailSource) recoverSince(ctx context.Context, _ position, since time.Time, skip map[string]bool, limit int) ([]MailMessage, bool, error) {
	// messages.list returns the newest first, so list the whole window and
	// start from its end.
	var ids []string
	capped := true
	pageToken := ""
	for page := 0; page < gmailRecoveryPages; page++ {
		query := url.Values{
			"q":          {fmt.Sprintf("in:inbox after:%d", since.Unix()-1)},
			"maxResults": {"500"},
		}
		if pageToken != "" {
			query.Set("pageToken", pageToken)
		}
		var resp struct {
			Messages []struct {
				ID string `json:"id"`
			} `json:"messages"`
			NextPageToken string `json:"nextPageToken"`
		}
		if err := g.h.googleGet(ctx, g.api("messages", query), &resp); err != nil {
			return nil, false, fmt.Errorf("gmail messages.list: %w", err)
		}
		for _, m := range resp.Messages {
			ids = append(ids, m.ID)
		}
		if resp.NextPageToken == "" {
			capped = false
			break
		}
		pageToken = resp.NextPageToken
	}
	slices.Reverse(ids)
	fetchN := min(len(ids), limit+len(skip)+10)
	fetched, err := g.fetchMessages(ctx, ids[:fetchN])
	if err != nil {
		return nil, false, err
	}
	var msgs []MailMessage
	for _, m := range fetched {
		if m.received.Before(since) || (m.received.Equal(since) && skip[m.ID]) {
			continue
		}
		msgs = append(msgs, m)
	}
	sortByReceived(msgs)
	more := capped || fetchN < len(ids) || len(msgs) > limit
	if len(msgs) > limit {
		msgs = msgs[:limit]
	}
	return msgs, more, nil
}

// fetchMessages loads the metadata of ids concurrently. Messages deleted in
// the meantime (404) are left out.
func (g *gmailSource) fetchMessages(ctx context.Context, ids []string) (map[string]MailMessage, error) {
	out := make(map[string]MailMessage, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		mu       sync.Mutex
		firstErr error
		wg       sync.WaitGroup
	)
	sem := make(chan struct{}, gmailFetchConcurrency)
	for _, id := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-sem }()
			m, ok, err := g.fetchMessage(ctx, id)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err != nil:
				if firstErr == nil {
					firstErr = err
					cancel()
				}
			case ok:
				out[id] = m
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("gmail messages.get: %w", err)
	}
	return out, nil
}

func (g *gmailSource) fetchMessage(ctx context.Context, id string) (MailMessage, bool, error) {
	query := url.Values{
		"format":          {"metadata"},
		"metadataHeaders": {"From", "To", "Cc", "Subject", "Date", "Message-ID"},
	}
	var resp struct {
		ID           string `json:"id"`
		ThreadID     string `json:"threadId"`
		Snippet      string `json:"snippet"`
		InternalDate string `json:"internalDate"`
		Payload      struct {
			Headers []struct {
				Name  string `json:"name"`
				Value string `json:"value"`
			} `json:"headers"`
		} `json:"payload"`
	}
	if err := g.h.googleGet(ctx, g.api("messages/"+url.PathEscape(id), query), &resp); err != nil {
		if status, _ := googleStatus(err); status == http.StatusNotFound {
			return MailMessage{}, false, nil
		}
		return MailMessage{}, false, fmt.Errorf("gmail messages.get: %w", err)
	}
	ms, err := strconv.ParseInt(resp.InternalDate, 10, 64)
	if err != nil {
		return MailMessage{}, false, fmt.Errorf("gmail messages.get: bad internalDate")
	}
	m := newMailMessage(g.accountID(), resp.ID, time.UnixMilli(ms).UTC())
	m.ThreadID = resp.ThreadID
	m.Snippet = cleanSnippet(resp.Snippet)
	for _, hdr := range resp.Payload.Headers {
		switch http.CanonicalHeaderKey(hdr.Name) {
		case "From":
			m.From = parseAddressList(hdr.Value)
		case "To":
			m.To = parseAddressList(hdr.Value)
		case "Cc":
			m.Cc = parseAddressList(hdr.Value)
		case "Subject":
			m.Subject = cleanSubject(hdr.Value)
		case "Date":
			if t, errDate := mail.ParseDate(hdr.Value); errDate == nil {
				m.Date = formatOutputTime(t)
			}
		case "Message-Id":
			m.MessageID = cleanText(hdr.Value, 998)
		}
	}
	return m, true, nil
}

// sortByReceived orders messages by received time, then id.
func sortByReceived(msgs []MailMessage) {
	slices.SortStableFunc(msgs, func(a, b MailMessage) int {
		if c := a.received.Compare(b.received); c != 0 {
			return c
		}
		switch {
		case a.ID < b.ID:
			return -1
		case a.ID > b.ID:
			return 1
		}
		return 0
	})
}
