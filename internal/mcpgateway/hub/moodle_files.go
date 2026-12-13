package hub

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	log "github.com/sirupsen/logrus"
)

const (
	// maxSubmissionFiles caps the files of one moodle_submit_files call.
	maxSubmissionFiles = 20
	// maxSubmissionBytes caps the bytes uploaded by one call: the new files
	// plus the kept ones (keep_existing).
	maxSubmissionBytes = 32 << 20
	// moodleFileArea is the file area of the assignsubmission_file plugin.
	moodleFileArea = "submission_files"
)

// MoodleFileInput is one file of moodle_submit_files.
type MoodleFileInput struct {
	Name          string `json:"name" jsonschema:"file name with extension, without folders, for example report.pdf"`
	ContentBase64 string `json:"content_base64,omitempty" jsonschema:"file content, base64 (standard alphabet), or for any larger file a ref from gateway__upload_file; set this or content_text"`
	ContentText   string `json:"content_text,omitempty" jsonschema:"file content as UTF-8 text, for text files; set this or content_base64"`
}

// MoodleSubmitFilesInput is the input of moodle_submit_files.
type MoodleSubmitFilesInput struct {
	AssignmentID int               `json:"assignment_id" jsonschema:"assignment_id from moodle_assignments"`
	Files        []MoodleFileInput `json:"files" jsonschema:"files to submit (1-20, at most 32 MiB together)"`
	// KeepExisting keeps the files already in the submission. Off replaces
	// them.
	KeepExisting bool `json:"keep_existing,omitempty" jsonschema:"keep the files already in the submission (a new file with the same name replaces the old one); default false replaces all submitted files"`
	Finalize     bool `json:"finalize,omitempty" jsonschema:"also submit for grading (the user accepts the submission statement); default false keeps a draft"`
}

// MoodleSubmittedFile is a file of the submission after saving.
type MoodleSubmittedFile struct {
	Name string `json:"name"`
	Path string `json:"path,omitempty" jsonschema:"folder, omitted for the top level"`
	Size int64  `json:"size"`
}

// MoodleSubmitFilesOutput is the output of moodle_submit_files.
type MoodleSubmitFilesOutput struct {
	AssignmentID int                   `json:"assignment_id"`
	Finalized    bool                  `json:"finalized"`
	Files        []MoodleSubmittedFile `json:"files" jsonschema:"every file of the submission after saving"`
	Submission   MoodleSubmission      `json:"submission"`
}

// moodleUpload is a file to put into the draft area.
type moodleUpload struct {
	name string
	path string
	data []byte
}

func (h *hub) registerMoodleFiles(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{
		Name: "moodle_submit_files",
		Description: "Upload files as the file submission of a Moodle assignment of the linked account. " +
			"By default the files replace the submitted files; keep_existing adds them instead. The online text of the submission is kept. " +
			"By default it stays a draft; finalize submits it for grading, which usually cannot be undone. " +
			"Assignments without drafts need finalize, because saving submits them. " +
			"Only do this when the user asked for this exact submission.",
		InputSchema: inputSchema[MoodleSubmitFilesInput](nil),
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolPtr(true), OpenWorldHint: boolPtr(true)},
	}, h.moodleSubmitFilesTool)
}

func (h *hub) moodleSubmitFilesTool(ctx context.Context, _ *mcp.CallToolRequest, in MoodleSubmitFilesInput) (*mcp.CallToolResult, MoodleSubmitFilesOutput, error) {
	ctx, cancel := h.toolContext(ctx)
	defer cancel()
	out, err := h.moodleSubmitFiles(ctx, in)
	if err != nil {
		return nil, MoodleSubmitFilesOutput{}, err
	}
	verb := "Saved a draft"
	if out.Finalized {
		verb = "Submitted for grading"
	}
	return textResult(fmt.Sprintf("%s with %d file(s) for assignment %d (status %s).", verb, len(out.Files), out.AssignmentID, out.Submission.Status)), out, nil
}

func (h *hub) moodleSubmitFiles(ctx context.Context, in MoodleSubmitFilesInput) (MoodleSubmitFilesOutput, error) {
	if in.AssignmentID <= 0 {
		return MoodleSubmitFilesOutput{}, errors.New("assignment_id is required")
	}
	uploads, total, err := decodeMoodleFiles(in.Files)
	if err != nil {
		return MoodleSubmitFilesOutput{}, err
	}
	acc := h.accounts.Moodle
	if acc == nil || acc.URL == "" || acc.Token == "" {
		return MoodleSubmitFilesOutput{}, errMoodleNotLinked
	}
	site := strings.TrimRight(acc.URL, "/")

	// Check the assignment's settings before writing anything: Moodle drops
	// files over its limits without a warning, after the old files are gone.
	cfg, err := h.moodleAssignConfig(ctx, in.AssignmentID)
	if err != nil {
		return MoodleSubmitFilesOutput{}, err
	}
	if !cfg.files {
		return MoodleSubmitFilesOutput{}, errors.New("this assignment does not accept file submissions")
	}
	if !cfg.drafts && !in.Finalize {
		return MoodleSubmitFilesOutput{}, errors.New("this assignment has no drafts: saving submits it for grading; call again with finalize: true if the user wants that")
	}
	// The raw read returns the online text as stored, with @@PLUGINFILE@@
	// references, so it can be saved back unchanged.
	before, err := h.moodleStatus(ctx, in.AssignmentID, true)
	if err != nil {
		return MoodleSubmitFilesOutput{}, err
	}
	current := before.pluginSubmission(cfg.team)

	if in.KeepExisting && current != nil {
		replaced := make(map[string]bool, len(uploads))
		for _, u := range uploads {
			replaced[u.name] = true
		}
		for _, f := range pluginFiles(current, "file", moodleFileArea) {
			if f.FilePath == "/" && replaced[f.FileName] {
				continue
			}
			data, errGet := h.moodleDownload(ctx, site, f.FileURL, maxSubmissionBytes-total)
			if errGet != nil {
				return MoodleSubmitFilesOutput{}, fmt.Errorf("keep existing file %q: %w", cleanText(f.FileName, 200), errGet)
			}
			total += len(data)
			uploads = append(uploads, moodleUpload{name: f.FileName, path: f.FilePath, data: data})
		}
	}
	if cfg.maxFiles > 0 && len(uploads) > cfg.maxFiles {
		return MoodleSubmitFilesOutput{}, fmt.Errorf("the submission would have %d files, but the assignment allows %d", len(uploads), cfg.maxFiles)
	}
	for _, u := range uploads {
		if cfg.maxBytes > 0 && int64(len(u.data)) > cfg.maxBytes {
			return MoodleSubmitFilesOutput{}, fmt.Errorf("%q is larger than the assignment's limit of %d bytes per file", cleanText(u.name, 200), cfg.maxBytes)
		}
	}

	itemID, err := h.moodleUploadDraft(ctx, site, uploads)
	if err != nil {
		return MoodleSubmitFilesOutput{}, err
	}

	save := url.Values{
		"assignmentid":                  {strconv.Itoa(in.AssignmentID)},
		"plugindata[files_filemanager]": {strconv.Itoa(itemID)},
	}
	// The online text plugin saves whatever the request holds, so a request
	// without its field would clear the text. Send the current text back.
	if text, format, ok := onlineText(current); ok {
		save.Set("plugindata[onlinetext_editor][text]", text)
		save.Set("plugindata[onlinetext_editor][format]", strconv.Itoa(format))
		save.Set("plugindata[onlinetext_editor][itemid]", "0")
	}
	var warnings []moodleWarning
	if err := h.moodleCall(ctx, "mod_assign_save_submission", save, &warnings); err != nil {
		return MoodleSubmitFilesOutput{}, err
	}
	if len(warnings) > 0 {
		return MoodleSubmitFilesOutput{}, fmt.Errorf("moodle did not save the submission: %s", cleanText(warnings[0].Message, 300))
	}

	out := MoodleSubmitFilesOutput{AssignmentID: in.AssignmentID, Files: []MoodleSubmittedFile{}}
	after, err := h.moodleStatus(ctx, in.AssignmentID, false)
	if err != nil {
		return out, fmt.Errorf("the submission was saved, but reading its status failed: %w", err)
	}
	saved := map[string]bool{}
	if sub := after.pluginSubmission(cfg.team); sub != nil {
		for _, f := range pluginFiles(sub, "file", moodleFileArea) {
			out.Files = append(out.Files, MoodleSubmittedFile{Name: cleanText(f.FileName, 255), Path: strings.TrimPrefix(f.FilePath, "/"), Size: f.FileSize})
			saved[f.FilePath+f.FileName] = true
		}
	}
	// Moodle also drops files of types the assignment does not accept, without
	// a warning. Check every file, new and kept, before finalizing.
	for _, u := range uploads {
		if !saved[u.path+u.name] {
			return out, fmt.Errorf("the submission was saved, but moodle did not keep %q; check the assignment's accepted file types", cleanText(u.name, 200))
		}
	}

	// Without drafts the save already submitted it for grading.
	if in.Finalize && cfg.drafts {
		if err := h.moodleFinalize(ctx, in.AssignmentID); err != nil {
			return out, err
		}
		if after, err = h.moodleStatus(ctx, in.AssignmentID, false); err != nil {
			return out, fmt.Errorf("the submission was submitted, but reading its status failed: %w", err)
		}
	}
	out.Finalized = in.Finalize
	out.Submission = after.summary()
	return out, nil
}

// moodleAssignConfig is what the submit tools need to know about an
// assignment before they write.
type moodleAssignConfig struct {
	drafts   bool  // submissions start as drafts
	team     bool  // group submission
	files    bool  // the file submission plugin is enabled
	maxFiles int   // 0: unknown
	maxBytes int64 // per file; 0: unknown
}

// moodleAssignConfig reads the assignment's settings. mod_assign_get_assignments
// without course ids covers every course of the user.
func (h *hub) moodleAssignConfig(ctx context.Context, assignID int) (moodleAssignConfig, error) {
	var resp struct {
		Courses []struct {
			Assignments []struct {
				ID               int `json:"id"`
				SubmissionDrafts int `json:"submissiondrafts"`
				TeamSubmission   int `json:"teamsubmission"`
				Configs          []struct {
					Plugin  string `json:"plugin"`
					Subtype string `json:"subtype"`
					Name    string `json:"name"`
					Value   string `json:"value"`
				} `json:"configs"`
			} `json:"assignments"`
		} `json:"courses"`
	}
	if err := h.moodleCall(ctx, "mod_assign_get_assignments", nil, &resp); err != nil {
		return moodleAssignConfig{}, err
	}
	for _, c := range resp.Courses {
		for _, a := range c.Assignments {
			if a.ID != assignID {
				continue
			}
			cfg := moodleAssignConfig{drafts: a.SubmissionDrafts != 0, team: a.TeamSubmission != 0}
			for _, conf := range a.Configs {
				if conf.Plugin != "file" || conf.Subtype != "assignsubmission" {
					continue
				}
				switch conf.Name {
				case "enabled":
					cfg.files = conf.Value == "1"
				case "maxfilesubmissions":
					cfg.maxFiles, _ = strconv.Atoi(conf.Value)
				case "maxsubmissionsizebytes":
					cfg.maxBytes, _ = strconv.ParseInt(conf.Value, 10, 64)
				}
			}
			return cfg, nil
		}
	}
	return moodleAssignConfig{}, fmt.Errorf("assignment %d is not in any of your courses", assignID)
}

// decodeMoodleFiles checks the input files and decodes their content.
func decodeMoodleFiles(files []MoodleFileInput) ([]moodleUpload, int, error) {
	if len(files) == 0 {
		return nil, 0, errors.New("files is required")
	}
	if len(files) > maxSubmissionFiles {
		return nil, 0, fmt.Errorf("at most %d files per call", maxSubmissionFiles)
	}
	seen := make(map[string]bool, len(files))
	uploads := make([]moodleUpload, 0, len(files))
	total := 0
	for i, f := range files {
		if err := checkMoodleFileName(f.Name); err != nil {
			return nil, 0, fmt.Errorf("files[%d]: %w", i, err)
		}
		if seen[f.Name] {
			return nil, 0, fmt.Errorf("files[%d]: duplicate name %q", i, f.Name)
		}
		seen[f.Name] = true
		var data []byte
		switch {
		case f.ContentBase64 != "" && f.ContentText != "":
			return nil, 0, fmt.Errorf("files[%d]: set content_base64 or content_text, not both", i)
		case f.ContentBase64 != "":
			decoded, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(f.ContentBase64), ""))
			if err != nil {
				return nil, 0, fmt.Errorf("files[%d]: content_base64 is not valid base64", i)
			}
			data = decoded
		default:
			data = []byte(f.ContentText)
		}
		if len(data) == 0 {
			return nil, 0, fmt.Errorf("files[%d]: %q is empty", i, f.Name)
		}
		total += len(data)
		if total > maxSubmissionBytes {
			return nil, 0, fmt.Errorf("the files are larger than %d bytes together", maxSubmissionBytes)
		}
		uploads = append(uploads, moodleUpload{name: f.Name, path: "/", data: data})
	}
	return uploads, total, nil
}

// checkMoodleFileName rejects names that Moodle would change (PARAM_FILE
// cleaning), so the name the caller gave is the name in the submission.
func checkMoodleFileName(name string) error {
	switch {
	case name == "":
		return errors.New("name is required")
	case len(name) > 255:
		return errors.New("name is longer than 255 bytes")
	case name == "." || name == "..":
		return fmt.Errorf("invalid name %q", name)
	case strings.TrimSpace(name) != name:
		return fmt.Errorf("name %q starts or ends with white space", name)
	case strings.ContainsAny(name, `/\:*?"<>|`):
		return fmt.Errorf("name %q contains one of / \\ : * ? \" < > |", name)
	}
	for _, r := range name {
		if unicode.IsControl(r) || r == unicode.ReplacementChar {
			return fmt.Errorf("name %q contains control or invalid characters", name)
		}
	}
	return nil
}

// moodleUploadDraft uploads files to a new draft area of the user
// (webservice/upload.php) and returns its item id. Files with another folder
// than "/" go up in further requests into the same draft area.
func (h *hub) moodleUploadDraft(ctx context.Context, site string, uploads []moodleUpload) (int, error) {
	var paths []string
	byPath := map[string][]moodleUpload{}
	for _, u := range uploads {
		if _, ok := byPath[u.path]; !ok {
			paths = append(paths, u.path)
		}
		byPath[u.path] = append(byPath[u.path], u)
	}
	itemID := 0
	for _, path := range paths {
		id, err := h.moodleUploadBatch(ctx, site, itemID, path, byPath[path])
		if err != nil {
			return 0, err
		}
		itemID = id
	}
	return itemID, nil
}

func (h *hub) moodleUploadBatch(ctx context.Context, site string, itemID int, path string, files []moodleUpload) (int, error) {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fields := [][2]string{
		{"token", h.accounts.Moodle.Token},
		{"filearea", "draft"},
		{"itemid", strconv.Itoa(itemID)},
		{"filepath", path},
	}
	for _, f := range fields {
		if err := mw.WriteField(f[0], f[1]); err != nil {
			return 0, fmt.Errorf("upload: build request: %w", err)
		}
	}
	for i, f := range files {
		part, err := mw.CreateFormFile("file_"+strconv.Itoa(i+1), f.name)
		if err != nil {
			return 0, fmt.Errorf("upload: build request: %w", err)
		}
		if _, err = part.Write(f.data); err != nil {
			return 0, fmt.Errorf("upload: build request: %w", err)
		}
	}
	if err := mw.Close(); err != nil {
		return 0, fmt.Errorf("upload: build request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, site+"/webservice/upload.php", &body)
	if err != nil {
		return 0, fmt.Errorf("upload: build request: %w", err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Accept", "application/json")
	var raw json.RawMessage
	if err = h.doJSONWith(h.moodleClient, req, &raw); err != nil {
		return 0, fmt.Errorf("upload: %w", err)
	}
	if len(raw) > 0 && raw[0] == '{' {
		var exc struct {
			ErrorCode string `json:"errorcode"`
			Message   string `json:"message"`
			Error     string `json:"error"`
		}
		if json.Unmarshal(raw, &exc) == nil {
			msg := exc.Message
			if msg == "" {
				msg = exc.Error
			}
			return 0, fmt.Errorf("upload: %w", &moodleError{Code: exc.ErrorCode, Message: msg})
		}
	}
	var results []struct {
		ItemID    int    `json:"itemid"`
		FileName  string `json:"filename"`
		ErrorType string `json:"errortype"`
		Error     string `json:"error"`
	}
	if err = json.Unmarshal(raw, &results); err != nil {
		return 0, fmt.Errorf("upload: decode response: %w", err)
	}
	if len(results) != len(files) {
		return 0, fmt.Errorf("upload: moodle stored %d of %d files", len(results), len(files))
	}
	for _, r := range results {
		if r.Error != "" || r.ErrorType != "" {
			return 0, fmt.Errorf("upload of %q failed: %s", cleanText(r.FileName, 200), cleanText(r.Error+" ("+r.ErrorType+")", 300))
		}
		if r.ItemID <= 0 || (itemID > 0 && r.ItemID != itemID) {
			return 0, errors.New("upload: moodle returned an unexpected draft item id")
		}
		itemID = r.ItemID
	}
	return itemID, nil
}

// moodleDownload fetches a submission file. The token goes in the POST body,
// and only to the linked site's web service file endpoint.
func (h *hub) moodleDownload(ctx context.Context, site, fileURL string, limit int) ([]byte, error) {
	if !strings.HasPrefix(fileURL, site+"/webservice/pluginfile.php/") {
		return nil, errors.New("the file is not on the linked Moodle site")
	}
	form := url.Values{"token": {h.accounts.Moodle.Token}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, fileURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := h.moodleClient.Do(req)
	if err != nil {
		return nil, cleanURLError(err)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Debugf("mcp hub: close response body: %v", errClose)
		}
	}()
	data, err := io.ReadAll(io.LimitReader(resp.Body, int64(limit)+1))
	if err != nil {
		return nil, fmt.Errorf("read file: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, &httpError{Status: resp.StatusCode, Body: data[:min(len(data), 4096)]}
	}
	if len(data) > limit {
		return nil, fmt.Errorf("the files are larger than %d bytes together", maxSubmissionBytes)
	}
	// webservice/pluginfile.php answers errors with a JSON exception and
	// status 200.
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		var exc struct {
			Exception string `json:"exception"`
			ErrorCode string `json:"errorcode"`
			Message   string `json:"message"`
			Error     string `json:"error"`
		}
		if json.Unmarshal(data, &exc) == nil && (exc.Exception != "" || exc.ErrorCode != "") {
			return nil, &moodleError{Code: exc.ErrorCode, Message: exc.Message + exc.Error}
		}
	}
	return data, nil
}

// pluginFiles lists the files of one file area of a submission plugin.
func pluginFiles(sub *moodleStatusSubmission, typ, area string) []moodleStatusFile {
	var out []moodleStatusFile
	for _, p := range sub.Plugins {
		if p.Type != typ {
			continue
		}
		for _, a := range p.FileAreas {
			if a.Area == area {
				out = append(out, a.Files...)
			}
		}
	}
	return out
}

// onlineText returns the submission's online text as stored (from a raw
// status read). ok is false when the assignment has no online text.
func onlineText(sub *moodleStatusSubmission) (text string, format int, ok bool) {
	if sub == nil {
		return "", 0, false
	}
	for _, p := range sub.Plugins {
		if p.Type != "onlinetext" {
			continue
		}
		for _, f := range p.EditorFields {
			if f.Name == "onlinetext" {
				return f.Text, f.Format, true
			}
		}
	}
	return "", 0, false
}
