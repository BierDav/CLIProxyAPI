package hub

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// fakeMoodleFiles is a Moodle site with one assignment (id 11) that accepts
// files and online text. Files ending in ".exe" are dropped on save, like a
// file type restriction.
type fakeMoodleFiles struct {
	t   *testing.T
	srv *httptest.Server

	mu sync.Mutex
	// Assignment settings.
	drafts   bool
	team     bool
	files    bool
	maxFiles int
	maxBytes int
	// Submission state. In team mode the files and text belong to the team
	// submission; the user's own record only carries a status.
	subFiles  map[string][]byte // top level files
	text      string            // stored online text
	status    string
	drafts2   map[int]map[string][]byte
	nextDraft int
	savedText []string // online text of each save request ("<none>" if absent)
	downloads []string
	uploads   int
	saves     int
	finalizes int
	uploadErr string
}

func newFakeMoodleFiles(t *testing.T) *fakeMoodleFiles {
	f := &fakeMoodleFiles{
		t:         t,
		drafts:    true,
		files:     true,
		maxFiles:  20,
		maxBytes:  1 << 20,
		subFiles:  map[string][]byte{"old.pdf": []byte("old content")},
		text:      `<p>intro <img src="@@PLUGINFILE@@/pic.png"></p>`,
		status:    "draft",
		drafts2:   map[int]map[string][]byte{},
		nextDraft: 500,
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeMoodleFiles) hub() *hub {
	return newHub(Accounts{Moodle: &config.MCPMoodleAccount{URL: f.srv.URL + "/", Token: "tok"}}, Options{Now: (&fakeClock{t: testNow}).Now})
}

// writes counts the requests that change Moodle state.
func (f *fakeMoodleFiles) writes() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.uploads + f.saves + f.finalizes
}

func (f *fakeMoodleFiles) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.URL.Query().Has("token") || r.URL.Query().Has("wstoken") || r.Method != http.MethodPost {
		f.t.Errorf("token in URL or not POST: %s %s", r.Method, r.URL)
	}
	switch {
	case r.URL.Path == "/webservice/upload.php":
		f.serveUpload(w, r)
	case strings.HasPrefix(r.URL.Path, "/webservice/pluginfile.php/"):
		if err := r.ParseForm(); err != nil || r.PostForm.Get("token") != "tok" {
			writeJSON(w, 200, map[string]any{"exception": "moodle_exception", "errorcode": "invalidtoken", "message": "Invalid token"})
			return
		}
		name := r.URL.Path[strings.LastIndexByte(r.URL.Path, '/')+1:]
		f.downloads = append(f.downloads, name)
		data, ok := f.subFiles[name]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/pdf")
		_, _ = w.Write(data)
	case r.URL.Path == "/webservice/rest/server.php":
		f.serveREST(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeMoodleFiles) serveUpload(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(1 << 20); err != nil || r.FormValue("token") != "tok" {
		writeJSON(w, 200, map[string]any{"exception": "moodle_exception", "errorcode": "invalidtoken", "message": "Invalid token"})
		return
	}
	f.uploads++
	if f.uploadErr != "" {
		writeJSON(w, 200, map[string]any{"exception": "file_exception", "errorcode": f.uploadErr, "message": "upload refused"})
		return
	}
	if r.FormValue("filearea") != "draft" || r.FormValue("filepath") != "/" {
		f.t.Errorf("filearea %q filepath %q", r.FormValue("filearea"), r.FormValue("filepath"))
	}
	item, _ := strconv.Atoi(r.FormValue("itemid"))
	if item <= 0 {
		item = f.nextDraft
		f.nextDraft++
	}
	if f.drafts2[item] == nil {
		f.drafts2[item] = map[string][]byte{}
	}
	results := []any{}
	for _, headers := range r.MultipartForm.File {
		for _, fh := range headers {
			file, err := fh.Open()
			if err != nil {
				f.t.Fatal(err)
			}
			data, _ := io.ReadAll(file)
			_ = file.Close()
			f.drafts2[item][fh.Filename] = data
			results = append(results, map[string]any{"component": "user", "filearea": "draft", "itemid": item, "filepath": "/", "filename": fh.Filename})
		}
	}
	writeJSON(w, 200, results)
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (f *fakeMoodleFiles) serveREST(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil || r.PostForm.Get("wstoken") != "tok" {
		writeJSON(w, 200, map[string]any{"exception": "moodle_exception", "errorcode": "invalidtoken", "message": "Invalid token"})
		return
	}
	switch r.URL.Query().Get("wsfunction") {
	case "mod_assign_get_assignments":
		configs := []any{}
		if f.files {
			configs = append(configs,
				map[string]any{"plugin": "file", "subtype": "assignsubmission", "name": "enabled", "value": "1"},
				map[string]any{"plugin": "file", "subtype": "assignsubmission", "name": "maxfilesubmissions", "value": strconv.Itoa(f.maxFiles)},
				map[string]any{"plugin": "file", "subtype": "assignsubmission", "name": "maxsubmissionsizebytes", "value": strconv.Itoa(f.maxBytes)})
		}
		configs = append(configs, map[string]any{"plugin": "onlinetext", "subtype": "assignsubmission", "name": "enabled", "value": "1"})
		writeJSON(w, 200, map[string]any{"courses": []any{map[string]any{"id": 1, "assignments": []any{
			map[string]any{"id": 10, "submissiondrafts": 1, "configs": []any{}},
			map[string]any{"id": 11, "submissiondrafts": boolInt(f.drafts), "teamsubmission": boolInt(f.team), "configs": configs},
		}}}})
	case "mod_assign_get_submission_status":
		files := []any{}
		names := make([]string, 0, len(f.subFiles))
		for name := range f.subFiles {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			files = append(files, map[string]any{
				"filename": name, "filepath": "/", "filesize": len(f.subFiles[name]),
				"fileurl": f.srv.URL + "/webservice/pluginfile.php/7/assignsubmission_file/submission_files/3/" + name + "?forcedownload=1",
			})
		}
		// Without the raw setting Moodle formats the text: embedded file
		// links become URLs and plain text becomes HTML.
		text := f.text
		if r.PostForm.Get("moodlewssettingraw") != "1" || r.PostForm.Get("moodlewssettingfileurl") != "0" {
			text = "<div class=\"text_to_html\">" + strings.ReplaceAll(text, "@@PLUGINFILE@@/", f.srv.URL+"/webservice/pluginfile.php/7/assignsubmission_onlinetext/submissions_onlinetext/3/") + "</div>"
		}
		data := map[string]any{
			"status": f.status, "timemodified": testNow.Unix(),
			"plugins": []any{
				map[string]any{"type": "file", "name": "File submissions", "fileareas": []any{map[string]any{"area": "submission_files", "files": files}}},
				map[string]any{"type": "onlinetext", "name": "Online text",
					"fileareas":    []any{map[string]any{"area": "submissions_onlinetext", "files": []any{}}},
					"editorfields": []any{map[string]any{"name": "onlinetext", "description": "Online text", "text": text, "format": 1}}},
			},
		}
		attempt := map[string]any{"submission": data}
		if f.team {
			attempt = map[string]any{"submission": map[string]any{"status": f.status, "plugins": []any{}}, "teamsubmission": data}
		}
		writeJSON(w, 200, map[string]any{"lastattempt": attempt})
	case "mod_assign_save_submission":
		f.saves++
		if r.PostForm.Has("plugindata[onlinetext_editor][text]") {
			f.text = r.PostForm.Get("plugindata[onlinetext_editor][text]")
			f.savedText = append(f.savedText, f.text)
		} else {
			f.text = ""
			f.savedText = append(f.savedText, "<none>")
		}
		item, _ := strconv.Atoi(r.PostForm.Get("plugindata[files_filemanager]"))
		if item > 0 {
			f.subFiles = map[string][]byte{}
			for name, data := range f.drafts2[item] {
				if !strings.HasSuffix(name, ".exe") {
					f.subFiles[name] = data
				}
			}
		}
		f.status = "draft"
		if !f.drafts {
			f.status = "submitted"
		}
		writeJSON(w, 200, []any{})
	case "mod_assign_submit_for_grading":
		f.finalizes++
		f.status = "submitted"
		writeJSON(w, 200, []any{})
	default:
		writeJSON(w, 200, map[string]any{"exception": "x", "errorcode": "invalidfunction", "message": "unknown"})
	}
}

func fileNames(files []MoodleSubmittedFile) []string {
	var names []string
	for _, f := range files {
		names = append(names, f.Name)
	}
	return names
}

func TestMoodleSubmitFilesReplace(t *testing.T) {
	f := newFakeMoodleFiles(t)
	h := f.hub()
	out, err := h.moodleSubmitFiles(context.Background(), MoodleSubmitFilesInput{AssignmentID: 11, Files: []MoodleFileInput{
		{Name: "report.pdf", ContentBase64: base64.StdEncoding.EncodeToString([]byte("%PDF-1.7 report"))},
		{Name: "notes.txt", ContentText: "hello"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if out.Finalized || out.Submission.Status != "draft" || !slices.Equal(fileNames(out.Files), []string{"notes.txt", "report.pdf"}) {
		t.Fatalf("out = %+v", out)
	}
	if string(f.subFiles["report.pdf"]) != "%PDF-1.7 report" || string(f.subFiles["notes.txt"]) != "hello" {
		t.Fatalf("stored files = %q", f.subFiles)
	}
	if len(f.downloads) != 0 || f.finalizes != 0 {
		t.Fatalf("downloads %v, finalizes %d", f.downloads, f.finalizes)
	}
	// The online text was read raw and sent back unchanged.
	if want := `<p>intro <img src="@@PLUGINFILE@@/pic.png"></p>`; len(f.savedText) != 1 || f.savedText[0] != want || f.text != want {
		t.Fatalf("online text = %q (saved %q)", f.text, f.savedText)
	}
}

func TestMoodleSubmitFilesKeepExistingAndFinalize(t *testing.T) {
	f := newFakeMoodleFiles(t)
	f.subFiles["same.txt"] = []byte("old same")
	h := f.hub()
	out, err := h.moodleSubmitFiles(context.Background(), MoodleSubmitFilesInput{
		AssignmentID: 11,
		Files:        []MoodleFileInput{{Name: "same.txt", ContentText: "new same"}, {Name: "report.pdf", ContentText: "r"}},
		KeepExisting: true,
		Finalize:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !out.Finalized || out.Submission.Status != "submitted" || !slices.Equal(fileNames(out.Files), []string{"old.pdf", "report.pdf", "same.txt"}) {
		t.Fatalf("out = %+v", out)
	}
	if string(f.subFiles["old.pdf"]) != "old content" || string(f.subFiles["same.txt"]) != "new same" {
		t.Fatalf("stored files = %q", f.subFiles)
	}
	if !slices.Equal(f.downloads, []string{"old.pdf"}) || f.uploads != 1 || f.finalizes != 1 {
		t.Fatalf("downloads %v, uploads %d, finalizes %d", f.downloads, f.uploads, f.finalizes)
	}
}

// A group assignment keeps its files in the team submission, even when the
// user's own record has a status of its own.
func TestMoodleSubmitFilesTeam(t *testing.T) {
	f := newFakeMoodleFiles(t)
	f.team = true
	out, err := f.hub().moodleSubmitFiles(context.Background(), MoodleSubmitFilesInput{
		AssignmentID: 11, Files: []MoodleFileInput{{Name: "report.pdf", ContentText: "r"}}, KeepExisting: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(fileNames(out.Files), []string{"old.pdf", "report.pdf"}) || !slices.Equal(f.downloads, []string{"old.pdf"}) {
		t.Fatalf("out = %+v, downloads %v", out, f.downloads)
	}
	if want := `<p>intro <img src="@@PLUGINFILE@@/pic.png"></p>`; f.text != want {
		t.Fatalf("online text = %q", f.text)
	}
}

// Without drafts, saving submits for grading: a draft request is refused, and
// finalize does not call submit_for_grading again.
func TestMoodleSubmitFilesNoDrafts(t *testing.T) {
	f := newFakeMoodleFiles(t)
	f.drafts = false
	h := f.hub()
	in := MoodleSubmitFilesInput{AssignmentID: 11, Files: []MoodleFileInput{{Name: "report.pdf", ContentText: "r"}}}
	if _, err := h.moodleSubmitFiles(context.Background(), in); err == nil || !strings.Contains(err.Error(), "no drafts") {
		t.Fatalf("draft request: %v", err)
	}
	if f.writes() != 0 {
		t.Fatal("a refused draft request wrote to Moodle")
	}
	in.Finalize = true
	out, err := h.moodleSubmitFiles(context.Background(), in)
	if err != nil || !out.Finalized || out.Submission.Status != "submitted" || f.finalizes != 0 {
		t.Fatalf("finalize: %+v %v (finalizes %d)", out, err, f.finalizes)
	}
}

// Limits Moodle would enforce by dropping files are checked before writing.
func TestMoodleSubmitFilesPreflight(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		setup func(f *fakeMoodleFiles)
		in    MoodleSubmitFilesInput
		want  string
	}{
		"too many with kept files": {
			setup: func(f *fakeMoodleFiles) { f.maxFiles = 2; f.subFiles["b.pdf"] = []byte("b") },
			in:    MoodleSubmitFilesInput{AssignmentID: 11, Files: []MoodleFileInput{{Name: "new.pdf", ContentText: "n"}}, KeepExisting: true, Finalize: true},
			want:  "would have 3 files, but the assignment allows 2",
		},
		"file too large": {
			setup: func(f *fakeMoodleFiles) { f.maxBytes = 3 },
			in:    MoodleSubmitFilesInput{AssignmentID: 11, Files: []MoodleFileInput{{Name: "big.pdf", ContentText: "four"}}},
			want:  "larger than the assignment's limit",
		},
		"kept file too large": {
			setup: func(f *fakeMoodleFiles) { f.maxBytes = 5 },
			in:    MoodleSubmitFilesInput{AssignmentID: 11, Files: []MoodleFileInput{{Name: "new.pdf", ContentText: "n"}}, KeepExisting: true, Finalize: true},
			want:  `"old.pdf" is larger than the assignment's limit`,
		},
		"no file submissions": {
			setup: func(f *fakeMoodleFiles) { f.files = false },
			in:    MoodleSubmitFilesInput{AssignmentID: 11, Files: []MoodleFileInput{{Name: "a.pdf", ContentText: "a"}}},
			want:  "does not accept file submissions",
		},
		"unknown assignment": {
			setup: func(*fakeMoodleFiles) {},
			in:    MoodleSubmitFilesInput{AssignmentID: 99, Files: []MoodleFileInput{{Name: "a.pdf", ContentText: "a"}}},
			want:  "not in any of your courses",
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeMoodleFiles(t)
			tc.setup(f)
			if _, err := f.hub().moodleSubmitFiles(ctx, tc.in); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if f.writes() != 0 {
				t.Fatal("wrote to Moodle")
			}
		})
	}
}

func TestMoodleSubmitFilesErrors(t *testing.T) {
	f := newFakeMoodleFiles(t)
	h := f.hub()
	ctx := context.Background()

	if _, err := h.moodleSubmitFiles(ctx, MoodleSubmitFilesInput{AssignmentID: 11, Files: []MoodleFileInput{{Name: "tool.exe", ContentText: "x"}}, Finalize: true}); err == nil || !strings.Contains(err.Error(), `did not keep "tool.exe"`) {
		t.Fatalf("dropped file: %v", err)
	}
	if f.finalizes != 0 {
		t.Fatal("finalized after Moodle dropped a file")
	}

	f.uploadErr = "userquotalimit"
	if _, err := h.moodleSubmitFiles(ctx, MoodleSubmitFilesInput{AssignmentID: 11, Files: []MoodleFileInput{{Name: "a.txt", ContentText: "x"}}}); err == nil || !strings.Contains(err.Error(), "userquotalimit") {
		t.Fatalf("upload error: %v", err)
	}
	f.uploadErr = ""

	bad := []MoodleSubmitFilesInput{
		{AssignmentID: 0, Files: []MoodleFileInput{{Name: "a.txt", ContentText: "x"}}},
		{AssignmentID: 11},
		{AssignmentID: 11, Files: []MoodleFileInput{{Name: "dir/a.txt", ContentText: "x"}}},
		{AssignmentID: 11, Files: []MoodleFileInput{{Name: " a.txt", ContentText: "x"}}},
		{AssignmentID: 11, Files: []MoodleFileInput{{Name: "..", ContentText: "x"}}},
		{AssignmentID: 11, Files: []MoodleFileInput{{Name: "a.txt"}}},
		{AssignmentID: 11, Files: []MoodleFileInput{{Name: "a.txt", ContentText: "x", ContentBase64: "eA=="}}},
		{AssignmentID: 11, Files: []MoodleFileInput{{Name: "a.txt", ContentBase64: "not base64!"}}},
		{AssignmentID: 11, Files: []MoodleFileInput{{Name: "a.txt", ContentText: "x"}, {Name: "a.txt", ContentText: "y"}}},
	}
	writes := f.writes()
	for _, in := range bad {
		if _, err := h.moodleSubmitFiles(ctx, in); err == nil {
			t.Fatalf("%+v accepted", in)
		}
	}
	if f.writes() != writes {
		t.Fatal("invalid input reached Moodle")
	}
}

// Token-bearing Moodle requests do not follow a redirect to another site:
// Go would resend the POST body (with the token) on a 307.
func TestMoodleRedirectToOtherSite(t *testing.T) {
	var leaked bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		leaked = strings.Contains(string(body), "tok")
		writeJSON(w, 200, map[string]any{})
	}))
	defer other.Close()
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer site.Close()
	h := newHub(Accounts{Moodle: &config.MCPMoodleAccount{URL: site.URL, Token: "tok"}}, Options{})
	var out any
	if err := h.moodleCall(context.Background(), "core_webservice_get_site_info", nil, &out); err == nil || !strings.Contains(err.Error(), "refused redirect") {
		t.Fatalf("err = %v", err)
	}
	if _, err := h.moodleUploadDraft(context.Background(), site.URL, []moodleUpload{{name: "a.txt", path: "/", data: []byte("a")}}); err == nil {
		t.Fatal("upload followed the redirect")
	}
	if _, err := h.moodleDownload(context.Background(), site.URL, site.URL+"/webservice/pluginfile.php/1/a", 100); err == nil {
		t.Fatal("download followed the redirect")
	}
	if leaked {
		t.Fatal("token sent to another site")
	}
}

// TestServerMoodleSubmitFiles calls the tool through an in-memory MCP session,
// so the inferred input schema and output validation are exercised.
func TestServerMoodleSubmitFiles(t *testing.T) {
	f := newFakeMoodleFiles(t)
	server := NewServer(Accounts{Moodle: f.hub().accounts.Moodle}, Options{Now: (&fakeClock{t: testNow}).Now})
	ctx := context.Background()
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = serverSession.Close() }()
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "test"}, nil).Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = session.Close() }()

	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "moodle_submit_files", Arguments: map[string]any{
		"assignment_id": 11,
		"files":         []any{map[string]any{"name": "report.pdf", "content_base64": base64.StdEncoding.EncodeToString([]byte("pdf"))}},
		"keep_existing": true,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("tool error: %+v", res.Content)
	}
	data, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var out MoodleSubmitFilesOutput
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	if out.Finalized || !slices.Equal(fileNames(out.Files), []string{"old.pdf", "report.pdf"}) || string(f.subFiles["report.pdf"]) != "pdf" {
		t.Fatalf("out = %s", data)
	}

	res, err = session.CallTool(ctx, &mcp.CallToolParams{Name: "moodle_submit_files", Arguments: map[string]any{"assignment_id": 11, "files": []any{}}})
	if err != nil || !res.IsError {
		t.Fatalf("empty files: %+v %v", res, err)
	}
}
