package hub

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestMoodleSubmitText(t *testing.T) {
	var calls []string
	var savedText string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil || r.PostForm.Get("wstoken") != "tok" {
			writeJSON(w, 200, map[string]any{"exception": "moodle_exception", "errorcode": "invalidtoken", "message": "Invalid token"})
			return
		}
		fn := r.URL.Query().Get("wsfunction")
		calls = append(calls, fn)
		switch fn {
		case "mod_assign_get_assignments":
			writeJSON(w, 200, map[string]any{"courses": []any{map[string]any{"id": 1, "assignments": []any{
				map[string]any{"id": 11, "submissiondrafts": 1},
				map[string]any{"id": 12, "submissiondrafts": 0},
				map[string]any{"id": 99, "submissiondrafts": 1},
			}}}})
		case "mod_assign_save_submission":
			if r.PostForm.Get("assignmentid") == "99" {
				writeJSON(w, 200, []any{map[string]any{"item": "x", "message": "Submissions are closed"}})
				return
			}
			savedText = r.PostForm.Get("plugindata[onlinetext_editor][text]")
			if r.PostForm.Get("plugindata[onlinetext_editor][format]") != "1" {
				t.Errorf("format = %q", r.PostForm.Get("plugindata[onlinetext_editor][format]"))
			}
			writeJSON(w, 200, []any{})
		case "mod_assign_submit_for_grading":
			if r.PostForm.Get("acceptsubmissionstatement") != "1" {
				t.Error("submission statement not accepted")
			}
			writeJSON(w, 200, []any{})
		case "mod_assign_get_submission_status":
			status := "draft"
			if strings.Contains(strings.Join(calls, ","), "mod_assign_submit_for_grading") || r.PostForm.Get("assignid") == "12" {
				status = "submitted"
			}
			writeJSON(w, 200, map[string]any{"lastattempt": map[string]any{"submission": map[string]any{"status": status, "timemodified": testNow.Unix()}}})
		default:
			writeJSON(w, 200, map[string]any{"exception": "x", "errorcode": "invalidfunction", "message": "unknown"})
		}
	}))
	defer srv.Close()
	h := newHub(Accounts{Moodle: &config.MCPMoodleAccount{URL: srv.URL, Token: "tok"}}, Options{Now: (&fakeClock{t: testNow}).Now})
	ctx := context.Background()

	out, err := h.moodleSubmit(ctx, MoodleSubmitInput{AssignmentID: 11, Text: "<p>answer</p>"})
	if err != nil || out.Finalized || out.Submission.Status != "draft" || savedText != "<p>answer</p>" {
		t.Fatalf("draft: %+v %v (text %q)", out, err, savedText)
	}
	if strings.Contains(strings.Join(calls, ","), "submit_for_grading") {
		t.Fatal("a draft must not be submitted for grading")
	}

	out, err = h.moodleSubmit(ctx, MoodleSubmitInput{AssignmentID: 11, Text: "final", Finalize: true})
	if err != nil || !out.Finalized || out.Submission.Status != "submitted" {
		t.Fatalf("finalize: %+v %v", out, err)
	}

	if _, err = h.moodleSubmit(ctx, MoodleSubmitInput{AssignmentID: 99, Text: "late"}); err == nil || !strings.Contains(err.Error(), "Submissions are closed") {
		t.Fatalf("closed assignment: %v", err)
	}
	// Without drafts, a draft request is refused before any write, and
	// finalize does not call submit_for_grading after the save submitted.
	calls = nil
	if _, err = h.moodleSubmit(ctx, MoodleSubmitInput{AssignmentID: 12, Text: "x"}); err == nil || !strings.Contains(err.Error(), "no drafts") {
		t.Fatalf("no-drafts draft: %v", err)
	}
	if strings.Contains(strings.Join(calls, ","), "save_submission") {
		t.Fatal("a refused draft request saved")
	}
	calls = nil
	out, err = h.moodleSubmit(ctx, MoodleSubmitInput{AssignmentID: 12, Text: "x", Finalize: true})
	if err != nil || !out.Finalized || out.Submission.Status != "submitted" || strings.Contains(strings.Join(calls, ","), "submit_for_grading") {
		t.Fatalf("no-drafts finalize: %+v %v (calls %v)", out, err, calls)
	}

	for _, bad := range []MoodleSubmitInput{{AssignmentID: 0, Text: "x"}, {AssignmentID: 1, Text: "  "}} {
		if _, err = h.moodleSubmit(ctx, bad); err == nil {
			t.Fatalf("%+v accepted", bad)
		}
	}
}
