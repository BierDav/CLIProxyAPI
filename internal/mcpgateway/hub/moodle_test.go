package hub

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func newMoodleEnv(t *testing.T) *hub {
	t.Helper()
	day := int64(86400)
	now := testNow.Unix()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/moodle/webservice/rest/server.php" || r.Method != http.MethodPost || r.URL.Query().Get("moodlewsrestformat") != "json" {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Has("wstoken") {
			t.Error("token sent in the URL")
		}
		if err := r.ParseForm(); err != nil || r.PostForm.Get("wstoken") != "tok" {
			writeJSON(w, 200, map[string]any{"exception": "moodle_exception", "errorcode": "invalidtoken", "message": "Invalid token"})
			return
		}
		switch r.URL.Query().Get("wsfunction") {
		case "core_webservice_get_site_info":
			writeJSON(w, 200, map[string]any{"userid": 42, "siteurl": "https://elearning.example.at", "fullname": "Student"})
		case "core_enrol_get_users_courses":
			if r.PostForm.Get("userid") != "42" {
				t.Errorf("userid = %q", r.PostForm.Get("userid"))
			}
			writeJSON(w, 200, []any{map[string]any{"id": 1, "fullname": "Math"}, map[string]any{"id": 2, "fullname": "Physics"}})
		case "mod_assign_get_assignments":
			var ids []string
			for k, v := range r.PostForm {
				if strings.HasPrefix(k, "courseids[") {
					ids = append(ids, v[0])
				}
			}
			slices.Sort(ids)
			courses := []any{}
			for _, id := range ids {
				switch id {
				case "1":
					courses = append(courses, map[string]any{"id": 1, "fullname": "Math", "assignments": []any{
						map[string]any{"id": 11, "cmid": 111, "name": "Future", "duedate": now + 3*day, "cutoffdate": now + 4*day, "allowsubmissionsfromdate": now - day},
						map[string]any{"id": 12, "cmid": 112, "name": "Recent", "duedate": now - 5*day},
						map[string]any{"id": 13, "cmid": 113, "name": "Old", "duedate": now - 30*day},
						map[string]any{"id": 14, "cmid": 114, "name": "No due date", "duedate": 0},
					}})
				case "2":
					courses = append(courses, map[string]any{"id": 2, "fullname": "Physics", "assignments": []any{
						map[string]any{"id": 21, "cmid": 211, "name": "Lab", "duedate": now + day},
					}})
				}
			}
			writeJSON(w, 200, map[string]any{"courses": courses, "warnings": []any{}})
		case "mod_assign_get_submission_status":
			switch r.PostForm.Get("assignid") {
			case "11":
				writeJSON(w, 200, map[string]any{"lastattempt": map[string]any{"submission": map[string]any{"status": "draft", "timemodified": now - day}, "gradingstatus": "notgraded"}})
			case "12":
				writeJSON(w, 200, map[string]any{"lastattempt": map[string]any{"submission": map[string]any{"status": "submitted", "timemodified": now - 6*day}, "gradingstatus": "graded"},
					"feedback": map[string]any{"grade": map[string]any{"grade": "9"}}})
			case "14":
				writeJSON(w, 200, map[string]any{"exception": "required_capability_exception", "errorcode": "nopermissions", "message": "no"})
			case "21":
				writeJSON(w, 200, map[string]any{"lastattempt": map[string]any{"submission": map[string]any{"status": "new"}, "teamsubmission": map[string]any{"status": "reopened", "timemodified": now}}})
			default:
				writeJSON(w, 200, map[string]any{})
			}
		default:
			writeJSON(w, 200, map[string]any{"exception": "x", "errorcode": "invalidfunction", "message": "unknown"})
		}
	}))
	t.Cleanup(srv.Close)
	clock := &fakeClock{t: testNow}
	h := newHub(Accounts{Moodle: &config.MCPMoodleAccount{URL: srv.URL + "/moodle/", Token: "tok"}}, Options{Now: clock.Now})
	return h
}

func TestMoodleAssignments(t *testing.T) {
	h := newMoodleEnv(t)
	site := strings.TrimSuffix(h.accounts.Moodle.URL, "/")
	intPtr := func(v int) *int { return &v }
	tests := []struct {
		name    string
		in      MoodleAssignmentsInput
		wantIDs []int
		wantErr string
	}{
		{name: "default past days", in: MoodleAssignmentsInput{}, wantIDs: []int{12, 21, 11, 14}},
		{name: "future only", in: MoodleAssignmentsInput{PastDays: intPtr(0)}, wantIDs: []int{21, 11, 14}},
		{name: "long window", in: MoodleAssignmentsInput{PastDays: intPtr(60)}, wantIDs: []int{13, 12, 21, 11, 14}},
		{name: "one course", in: MoodleAssignmentsInput{CourseID: intPtr(2)}, wantIDs: []int{21}},
		{name: "not enrolled", in: MoodleAssignmentsInput{CourseID: intPtr(9)}, wantErr: "not enrolled"},
		{name: "bad past days", in: MoodleAssignmentsInput{PastDays: intPtr(-1)}, wantErr: "past_days"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			out, err := h.moodleAssignments(context.Background(), tc.in)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var ids []int
			for _, a := range out.Assignments {
				ids = append(ids, a.AssignmentID)
			}
			if !slices.Equal(ids, tc.wantIDs) {
				t.Fatalf("ids = %v, want %v", ids, tc.wantIDs)
			}
		})
	}

	out, err := h.moodleAssignments(context.Background(), MoodleAssignmentsInput{})
	if err != nil {
		t.Fatal(err)
	}
	byID := map[int]MoodleAssignment{}
	for _, a := range out.Assignments {
		byID[a.AssignmentID] = a
	}
	future := byID[11]
	if future.CourseName != "Math" || future.CMID != 111 || future.URL != site+"/mod/assign/view.php?id=111" ||
		future.DueAt != "2026-12-09T12:00:00Z" || future.CutoffAt != "2026-12-10T12:00:00Z" || future.AllowFrom != "2026-12-05T12:00:00Z" {
		t.Errorf("future = %+v", future)
	}
	checks := map[int]MoodleSubmission{
		11: {Status: "draft", LastModified: "2026-12-05T12:00:00Z"},
		12: {Status: "submitted", Graded: true, LastModified: "2026-11-30T12:00:00Z"},
		14: {Status: "none"},
		21: {Status: "reopened", LastModified: "2026-12-06T12:00:00Z"},
	}
	for id, want := range checks {
		if got := byID[id].Submission; got != want {
			t.Errorf("assignment %d submission = %+v, want %+v", id, got, want)
		}
	}
	if byID[14].DueAt != "" {
		t.Errorf("no due date rendered as %q", byID[14].DueAt)
	}

	h.accounts.Moodle.Token = "bad"
	if _, err := h.moodleAssignments(context.Background(), MoodleAssignmentsInput{}); err == nil || !strings.Contains(err.Error(), "invalidtoken") || strings.Contains(err.Error(), "bad") {
		t.Fatalf("bad token err = %v", err)
	}
	none := newHub(Accounts{}, Options{})
	if _, err := none.moodleAssignments(context.Background(), MoodleAssignmentsInput{}); err == nil {
		t.Fatal("unlinked moodle accepted")
	}
}
