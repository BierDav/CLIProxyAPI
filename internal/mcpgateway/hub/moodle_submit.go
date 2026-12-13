package hub

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// maxSubmissionText caps an online text submission.
const maxSubmissionText = 200_000

// MoodleSubmitInput is the input of moodle_submit_text.
type MoodleSubmitInput struct {
	AssignmentID int    `json:"assignment_id" jsonschema:"assignment_id from moodle_assignments"`
	Text         string `json:"text" jsonschema:"online text of the submission (HTML or plain text); replaces the current online text"`
	// Finalize submits for grading after saving. Leave it off to keep a draft
	// the user can review in Moodle.
	Finalize bool `json:"finalize,omitempty" jsonschema:"also submit for grading (the user accepts the submission statement); default false keeps a draft"`
}

// MoodleSubmitOutput is the output of moodle_submit_text.
type MoodleSubmitOutput struct {
	AssignmentID int              `json:"assignment_id"`
	Finalized    bool             `json:"finalized"`
	Submission   MoodleSubmission `json:"submission"`
}

func (h *hub) registerMoodleSubmit(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{
		Name: "moodle_submit_text",
		Description: "Save an online text submission for a Moodle assignment of the linked account, replacing its current online text. " +
			"By default it stays a draft; finalize submits it for grading, which usually cannot be undone. " +
			"Assignments without drafts need finalize, because saving submits them. " +
			"Only do this when the user asked for this exact submission.",
		InputSchema: inputSchema[MoodleSubmitInput](nil),
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolPtr(true), OpenWorldHint: boolPtr(true)},
	}, h.moodleSubmitTool)
}

func (h *hub) moodleSubmitTool(ctx context.Context, _ *mcp.CallToolRequest, in MoodleSubmitInput) (*mcp.CallToolResult, MoodleSubmitOutput, error) {
	ctx, cancel := h.toolContext(ctx)
	defer cancel()
	out, err := h.moodleSubmit(ctx, in)
	if err != nil {
		return nil, MoodleSubmitOutput{}, err
	}
	verb := "Saved a draft"
	if out.Finalized {
		verb = "Submitted for grading"
	}
	return textResult(fmt.Sprintf("%s for assignment %d (status %s).", verb, out.AssignmentID, out.Submission.Status)), out, nil
}

func (h *hub) moodleSubmit(ctx context.Context, in MoodleSubmitInput) (MoodleSubmitOutput, error) {
	if in.AssignmentID <= 0 {
		return MoodleSubmitOutput{}, errors.New("assignment_id is required")
	}
	if strings.TrimSpace(in.Text) == "" {
		return MoodleSubmitOutput{}, errors.New("text is required")
	}
	if len(in.Text) > maxSubmissionText {
		return MoodleSubmitOutput{}, fmt.Errorf("text is longer than %d bytes", maxSubmissionText)
	}
	// Without drafts, saving submits for grading, so a draft is impossible.
	cfg, err := h.moodleAssignConfig(ctx, in.AssignmentID)
	if err != nil {
		return MoodleSubmitOutput{}, err
	}
	if !cfg.drafts && !in.Finalize {
		return MoodleSubmitOutput{}, errors.New("this assignment has no drafts: saving submits it for grading; call again with finalize: true if the user wants that")
	}
	id := strconv.Itoa(in.AssignmentID)
	// mod_assign_save_submission returns a list of warnings; an empty list
	// means the text was saved.
	var warnings []moodleWarning
	save := url.Values{
		"assignmentid":                          {id},
		"plugindata[onlinetext_editor][text]":   {in.Text},
		"plugindata[onlinetext_editor][format]": {"1"},
		"plugindata[onlinetext_editor][itemid]": {"0"},
	}
	if err := h.moodleCall(ctx, "mod_assign_save_submission", save, &warnings); err != nil {
		return MoodleSubmitOutput{}, err
	}
	if len(warnings) > 0 {
		return MoodleSubmitOutput{}, fmt.Errorf("moodle did not save the submission: %s", cleanText(warnings[0].Message, 300))
	}
	out := MoodleSubmitOutput{AssignmentID: in.AssignmentID}
	// Without drafts the save already submitted it for grading.
	if in.Finalize && cfg.drafts {
		if err := h.moodleFinalize(ctx, in.AssignmentID); err != nil {
			return out, err
		}
	}
	out.Finalized = in.Finalize
	status, err := h.moodleSubmission(ctx, in.AssignmentID)
	if err != nil {
		return out, fmt.Errorf("the submission was saved, but reading its status failed: %w", err)
	}
	out.Submission = status
	return out, nil
}

// moodleWarning is one entry of a Moodle warnings list.
type moodleWarning struct {
	Item    string `json:"item"`
	Message string `json:"message"`
}

// moodleFinalize submits the saved draft for grading, accepting the
// submission statement.
func (h *hub) moodleFinalize(ctx context.Context, assignID int) error {
	var warnings []moodleWarning
	params := url.Values{"assignmentid": {strconv.Itoa(assignID)}, "acceptsubmissionstatement": {"1"}}
	if err := h.moodleCall(ctx, "mod_assign_submit_for_grading", params, &warnings); err != nil {
		return err
	}
	if len(warnings) > 0 {
		return fmt.Errorf("the draft was saved, but moodle did not submit it for grading: %s", cleanText(warnings[0].Message, 300))
	}
	return nil
}
