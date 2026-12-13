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

	mu        sync.Mutex
	files     map[string][]byte // submission files (top level)
	text      string            // stored online text
	status    string
	drafts    map[int]map[string][]byte
	nextDraft int
	savedText []string // online text of each save request ("<none>" if absent)
	downloads []string
	uploads   int
	uploadErr string
}

func newFakeMoodleFiles(t *testing.T) *fakeMoodleFiles {
	f := &fakeMoodleFiles{
		t:         t,
		files:     map[string][]byte{"old.pdf": []byte("old content")},
		text:      `<p>intro <img src="@@PLUGINFILE@@/pic.png"></p>`,
		status:    "draft",
		drafts:    map[int]map[string][]byte{},
		nextDraft: 500,
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeMoodleFiles) hub() *hub {
	return newHub(Accounts{Moodle: &config.MCPMoodleAccount{URL: f.srv.URL + "/", Token: "tok"}}, Options{Now: (&fakeClock{t: testNow}).Now})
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
		data, ok := f.files[name]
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
	if f.drafts[item] == nil {
		f.drafts[item] = map[string][]byte{}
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
			f.drafts[item][fh.Filename] = data
			results = append(results, map[string]any{"component": "user", "filearea": "draft", "itemid": item, "filepath": "/", "filename": fh.Filename})
		}
	}
	writeJSON(w, 200, results)
}

func (f *fakeMoodleFiles) serveREST(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil || r.PostForm.Get("wstoken") != "tok" {
		writeJSON(w, 200, map[string]any{"exception": "moodle_exception", "errorcode": "invalidtoken", "message": "Invalid token"})
		return
	}
	switch r.URL.Query().Get("wsfunction") {
	case "mod_assign_get_submission_status":
		files := []any{}
		names := make([]string, 0, len(f.files))
		for name := range f.files {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			files = append(files, map[string]any{
				"filename": name, "filepath": "/", "filesize": len(f.files[name]),
				"fileurl": f.srv.URL + "/webservice/pluginfile.php/7/assignsubmission_file/submission_files/3/" + name + "?forcedownload=1",
			})
		}
		base := f.srv.URL + "/webservice/pluginfile.php/7/assignsubmission_onlinetext/submissions_onlinetext/3/"
		writeJSON(w, 200, map[string]any{"lastattempt": map[string]any{"submission": map[string]any{
			"status": f.status, "timemodified": testNow.Unix(),
			"plugins": []any{
				map[string]any{"type": "file", "name": "File submissions", "fileareas": []any{map[string]any{"area": "submission_files", "files": files}}},
				map[string]any{"type": "onlinetext", "name": "Online text",
					"fileareas":    []any{map[string]any{"area": "submissions_onlinetext", "files": []any{map[string]any{"filename": "pic.png", "filepath": "/", "fileurl": base + "pic.png"}}}},
					"editorfields": []any{map[string]any{"name": "onlinetext", "description": "Online text", "text": strings.ReplaceAll(f.text, "@@PLUGINFILE@@/", base), "format": 1}}},
			},
		}}})
	case "mod_assign_save_submission":
		if r.PostForm.Has("plugindata[onlinetext_editor][text]") {
			f.text = r.PostForm.Get("plugindata[onlinetext_editor][text]")
			f.savedText = append(f.savedText, f.text)
		} else {
			f.text = ""
			f.savedText = append(f.savedText, "<none>")
		}
		item, _ := strconv.Atoi(r.PostForm.Get("plugindata[files_filemanager]"))
		if item > 0 {
			f.files = map[string][]byte{}
			for name, data := range f.drafts[item] {
				if !strings.HasSuffix(name, ".exe") {
					f.files[name] = data
				}
			}
		}
		writeJSON(w, 200, []any{})
	case "mod_assign_submit_for_grading":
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
	if string(f.files["report.pdf"]) != "%PDF-1.7 report" || string(f.files["notes.txt"]) != "hello" {
		t.Fatalf("stored files = %q", f.files)
	}
	if len(f.downloads) != 0 {
		t.Fatalf("downloaded %v without keep_existing", f.downloads)
	}
	// The online text was sent back with its embedded file reference
	// restored, so it survives the save unchanged.
	if want := `<p>intro <img src="@@PLUGINFILE@@/pic.png"></p>`; len(f.savedText) != 1 || f.savedText[0] != want || f.text != want {
		t.Fatalf("online text = %q (saved %q)", f.text, f.savedText)
	}
}

func TestMoodleSubmitFilesKeepExistingAndFinalize(t *testing.T) {
	f := newFakeMoodleFiles(t)
	f.files["same.txt"] = []byte("old same")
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
	if string(f.files["old.pdf"]) != "old content" || string(f.files["same.txt"]) != "new same" {
		t.Fatalf("stored files = %q", f.files)
	}
	if !slices.Equal(f.downloads, []string{"old.pdf"}) || f.uploads != 1 {
		t.Fatalf("downloads %v, uploads %d", f.downloads, f.uploads)
	}
}

func TestMoodleSubmitFilesErrors(t *testing.T) {
	f := newFakeMoodleFiles(t)
	h := f.hub()
	ctx := context.Background()

	if _, err := h.moodleSubmitFiles(ctx, MoodleSubmitFilesInput{AssignmentID: 11, Files: []MoodleFileInput{{Name: "tool.exe", ContentText: "x"}}}); err == nil || !strings.Contains(err.Error(), `did not keep "tool.exe"`) {
		t.Fatalf("dropped file: %v", err)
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
	uploads := f.uploads
	for _, in := range bad {
		if _, err := h.moodleSubmitFiles(ctx, in); err == nil {
			t.Fatalf("%+v accepted", in)
		}
	}
	if f.uploads != uploads {
		t.Fatal("invalid input reached Moodle")
	}
}

func TestPluginfileBase(t *testing.T) {
	got := pluginfileBase("https://m.example/webservice/pluginfile.php/7/assignsubmission_onlinetext/submissions_onlinetext/3/sub/pic.png")
	if want := "https://m.example/webservice/pluginfile.php/7/assignsubmission_onlinetext/submissions_onlinetext/3/"; got != want {
		t.Fatalf("got %q", got)
	}
	if got := pluginfileBase("https://m.example/other/7/x"); got != "" {
		t.Fatalf("got %q", got)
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
	if out.Finalized || !slices.Equal(fileNames(out.Files), []string{"old.pdf", "report.pdf"}) || string(f.files["report.pdf"]) != "pdf" {
		t.Fatalf("out = %s", data)
	}

	res, err = session.CallTool(ctx, &mcp.CallToolParams{Name: "moodle_submit_files", Arguments: map[string]any{"assignment_id": 11, "files": []any{}}})
	if err != nil || !res.IsError {
		t.Fatalf("empty files: %+v %v", res, err)
	}
}
