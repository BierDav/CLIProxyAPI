package hub

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"
)

func newContactsEnv(t *testing.T) (*hub, *fakeGoogle) {
	t.Helper()
	g, srv := newFakeGoogle(t)
	clock := &fakeClock{t: testNow}
	h := newHub(Accounts{Google: &GoogleAccount{Email: "me@example.com", RefreshToken: "refresh-1", ClientID: "client-id", ClientSecret: "client-secret"}},
		Options{Now: clock.Now, GoogleTokenURL: srv.URL + "/token", GmailBaseURL: srv.URL, PeopleBaseURL: srv.URL})
	g.people["people/c1"] = &googlePerson{
		ResourceName: "people/c1", Etag: "etag-1",
		Metadata: &personMetadata{Sources: []struct {
			Type       string `json:"type"`
			UpdateTime string `json:"updateTime"`
		}{{Type: "PROFILE", UpdateTime: "2026-12-01T00:00:00Z"}, {Type: "CONTACT", UpdateTime: "2026-11-02T10:20:30.123Z"}}},
		Names:          []personName{{DisplayName: "Anna Berger", GivenName: "Anna", FamilyName: "Berger", HonorificPrefix: "Dr."}},
		Nicknames:      []personValue{{Value: "Anni"}},
		PhoneNumbers:   []personPhone{{Value: "0664 1234567", CanonicalForm: "+436641234567", Type: "mobile"}},
		EmailAddresses: []personEmail{{Value: "anna@example.at", Type: "home"}},
		Organizations:  []personOrg{{Name: "FH OÖ", Title: "Lecturer"}},
		Birthdays:      []personBirthday{{Date: &googleDate{Month: 3, Day: 9}}, {Date: &googleDate{Year: 1990, Month: 3, Day: 9}, Text: "9 March"}},
		Addresses:      []personAddress{{FormattedValue: "Hauptstraße 1\n4020 Linz", City: "Linz", PostalCode: "4020", Country: "Austria", Type: "home"}},
	}
	g.people["people/c2"] = &googlePerson{ResourceName: "people/c2", Etag: "etag-1", Names: []personName{{DisplayName: "Ben"}}}
	g.starred["people/c1"] = true
	return h, g
}

func TestContactsList(t *testing.T) {
	h, g := newContactsEnv(t)
	ctx := context.Background()

	_, out, err := h.contactsListTool(ctx, nil, ContactsListInput{PageSize: 1, RequestSyncToken: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Contacts) != 1 || out.NextPageToken != "1" || out.NextSyncToken != "" {
		t.Fatalf("page 1 = %+v", out)
	}
	c := out.Contacts[0]
	want := Contact{
		ResourceName: "people/c1", Etag: "etag-1",
		Names:         []ContactName{{DisplayName: "Anna Berger", GivenName: "Anna", FamilyName: "Berger", Prefix: "Dr."}},
		Nicknames:     []string{"Anni"},
		Phones:        []ContactPhone{{Value: "0664 1234567", Canonical: "+436641234567", Type: "mobile"}},
		Emails:        []ContactEmail{{Value: "anna@example.at", Type: "home"}},
		Organizations: []ContactOrganization{{Name: "FH OÖ", Title: "Lecturer"}},
		Birthdays:     []ContactBirthday{{Date: "--03-09"}, {Date: "1990-03-09", Text: "9 March"}},
		Addresses:     []ContactAddress{{Formatted: "Hauptstraße 1\n4020 Linz", City: "Linz", PostalCode: "4020", Country: "Austria", Type: "home"}},
		Starred:       true,
		UpdatedAt:     "2026-11-02T10:20:30Z",
	}
	if !contactsEqual(c, want) {
		t.Fatalf("contact = %+v\nwant      %+v", c, want)
	}
	if g.lastQuery.Get("requestSyncToken") != "true" || g.lastQuery.Get("pageSize") != "1" {
		t.Errorf("query = %v", g.lastQuery)
	}

	_, out, err = h.contactsListTool(ctx, nil, ContactsListInput{PageSize: 1, PageToken: out.NextPageToken, RequestSyncToken: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Contacts) != 1 || out.Contacts[0].Starred || out.NextPageToken != "" || out.NextSyncToken != "sync-1" {
		t.Fatalf("page 2 = %+v", out)
	}

	// Incremental sync returns changed and deleted contacts.
	g.syncChanges = []googlePerson{
		{ResourceName: "people/c2", Etag: "etag-2", Names: []personName{{DisplayName: "Ben B"}}},
		{ResourceName: "people/c3", Etag: "etag-9", Metadata: &personMetadata{Deleted: true}},
	}
	_, out, err = h.contactsListTool(ctx, nil, ContactsListInput{SyncToken: "sync-1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Contacts) != 2 || out.Contacts[0].Deleted || !out.Contacts[1].Deleted || out.Contacts[1].ResourceName != "people/c3" || out.NextSyncToken != "sync-2" {
		t.Fatalf("sync = %+v", out)
	}
	if g.lastQuery.Get("syncToken") != "sync-1" || g.lastQuery.Get("requestSyncToken") != "true" {
		t.Errorf("sync query = %v", g.lastQuery)
	}

	_, _, err = h.contactsListTool(ctx, nil, ContactsListInput{SyncToken: "old"})
	if err == nil || !strings.Contains(err.Error(), "sync_token_expired") {
		t.Fatalf("expired sync token err = %v", err)
	}
	if _, _, err = h.contactsListTool(ctx, nil, ContactsListInput{PageSize: 1001}); err == nil {
		t.Fatal("page_size 1001 accepted")
	}
	if g.tokenCalls != 1 {
		t.Errorf("token refreshed %d times, want 1 (cached)", g.tokenCalls)
	}
}

func contactsEqual(a, b Contact) bool {
	return a.ResourceName == b.ResourceName && a.Etag == b.Etag && slices.Equal(a.Names, b.Names) && slices.Equal(a.Nicknames, b.Nicknames) &&
		slices.Equal(a.Phones, b.Phones) && slices.Equal(a.Emails, b.Emails) && slices.Equal(a.Organizations, b.Organizations) &&
		slices.Equal(a.Birthdays, b.Birthdays) && slices.Equal(a.Addresses, b.Addresses) && a.Starred == b.Starred &&
		a.UpdatedAt == b.UpdatedAt && a.Deleted == b.Deleted
}

func TestContactsGetCreateUpdate(t *testing.T) {
	h, g := newContactsEnv(t)
	ctx := context.Background()

	if _, _, err := h.contactsGetTool(ctx, nil, ContactsGetInput{ResourceName: "people/../x"}); err == nil {
		t.Fatal("bad resource name accepted")
	}
	_, c, err := h.contactsGetTool(ctx, nil, ContactsGetInput{ResourceName: "people/c2"})
	if err != nil || c.ResourceName != "people/c2" || c.Names[0].DisplayName != "Ben" {
		t.Fatalf("get = %+v, %v", c, err)
	}

	starred := true
	names := []ContactNameInput{{DisplayName: "Clara Huber"}}
	birthdays := []ContactBirthdayInput{{Date: "--02-29"}}
	_, created, err := h.contactsCreateTool(ctx, nil, ContactsCreateInput{Contact: ContactInput{Names: &names, Birthdays: &birthdays, Starred: &starred}})
	if err != nil {
		t.Fatal(err)
	}
	if !created.Starred || created.Birthdays[0].Date != "--02-29" || g.people[created.ResourceName].Names[0].UnstructuredName != "Clara Huber" {
		t.Fatalf("created = %+v", created)
	}

	tests := []struct {
		name       string
		etag       string
		contact    ContactInput
		wantErr    string
		wantFields string
		check      func(t *testing.T, c Contact)
	}{
		{
			name: "etag mismatch", etag: "etag-0",
			contact: ContactInput{Nicknames: &[]string{"x"}}, wantErr: "etag_mismatch",
		},
		{
			name: "only present fields replaced", etag: "etag-1",
			contact:    ContactInput{Phones: &[]ContactPhone{{Value: "+43 1 234", Type: "work"}}, Emails: &[]ContactEmail{}},
			wantFields: "phoneNumbers,emailAddresses",
			check: func(t *testing.T, c Contact) {
				if len(c.Phones) != 1 || c.Phones[0].Value != "+43 1 234" || len(c.Emails) != 0 || c.Nicknames[0] != "Anni" || !c.Starred || c.Etag != "etag-2" {
					t.Errorf("updated = %+v", c)
				}
			},
		},
		{
			name: "starred only, stale etag", etag: "etag-1",
			contact: ContactInput{Starred: new(bool)}, wantErr: "etag_mismatch",
		},
		{
			name: "starred only", etag: "etag-2",
			contact: ContactInput{Starred: new(bool)},
			check: func(t *testing.T, c Contact) {
				if c.Starred || g.starred["people/c1"] {
					t.Errorf("still starred: %+v", c)
				}
			},
		},
		{
			name: "bad birthday", etag: "etag-3",
			contact: ContactInput{Birthdays: &[]ContactBirthdayInput{{Date: "03/09"}}}, wantErr: "YYYY-MM-DD",
		},
		{
			name: "nothing to update", etag: "etag-3", wantErr: "no fields",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g.lastQuery = nil
			_, c, err := h.contactsUpdateTool(ctx, nil, ContactsUpdateInput{ResourceName: "people/c1", Etag: tc.etag, Contact: tc.contact})
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantFields != "" && g.lastQuery.Get("updatePersonFields") != tc.wantFields {
				// The last People call is the update unless starred changed.
				t.Errorf("updatePersonFields = %q, want %q", g.lastQuery.Get("updatePersonFields"), tc.wantFields)
			}
			tc.check(t, c)
		})
	}
}

func TestGoogleTokenRefresh(t *testing.T) {
	h, g := newContactsEnv(t)
	ctx := context.Background()
	if _, _, err := h.contactsGetTool(ctx, nil, ContactsGetInput{ResourceName: "people/c2"}); err != nil {
		t.Fatal(err)
	}
	// A rejected token is dropped and the call retried once with a new one.
	g.rejectToken = "access-1"
	if _, _, err := h.contactsGetTool(ctx, nil, ContactsGetInput{ResourceName: "people/c2"}); err != nil {
		t.Fatal(err)
	}
	if g.tokenCalls != 2 {
		t.Errorf("token calls = %d, want 2", g.tokenCalls)
	}
	// Expiry: a token is renewed shortly before it expires.
	clock := &fakeClock{t: testNow}
	h.now = clock.Now
	h.accessToken, h.tokenExpiry = "access-2", testNow.Add(time.Minute)
	if _, _, err := h.contactsGetTool(ctx, nil, ContactsGetInput{ResourceName: "people/c2"}); err != nil {
		t.Fatal(err)
	}
	if g.tokenCalls != 3 {
		t.Errorf("token calls = %d, want 3", g.tokenCalls)
	}

	bad := newHub(Accounts{Google: &GoogleAccount{Email: "x", RefreshToken: "wrong", ClientID: "client-id", ClientSecret: "client-secret"}},
		Options{GoogleTokenURL: h.tokenURL, PeopleBaseURL: h.peopleURL})
	_, _, err := bad.contactsGetTool(ctx, nil, ContactsGetInput{ResourceName: "people/c2"})
	if err == nil || !strings.Contains(err.Error(), "invalid_grant") || strings.Contains(err.Error(), "wrong") {
		t.Fatalf("bad refresh token err = %v", err)
	}
	none := newHub(Accounts{}, Options{})
	if _, _, err := none.contactsGetTool(ctx, nil, ContactsGetInput{ResourceName: "people/c2"}); err == nil || !strings.Contains(err.Error(), "no Google account") {
		t.Fatalf("unlinked err = %v", err)
	}
}
