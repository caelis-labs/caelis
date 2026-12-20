package tuiapp

import (
	"context"
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/internal/controlprompt"
)

type SubmissionMode = controlprompt.SubmissionMode

const (
	SubmissionModeDefault    = controlprompt.SubmissionModeDefault
	SubmissionModeOverlay    = controlprompt.SubmissionModeOverlay
	SubmissionModeActiveTurn = controlprompt.SubmissionModeActiveTurn
)

// Attachment describes one inline attachment token in the composer.
// Offset is measured in rune positions within Text.
type Attachment struct {
	preparation *imagePreparation
	Name        string
	Offset      int
}

// Submission is the structured payload emitted by the composer.
type Submission struct {
	OperationID         string
	expectedTarget      appserver.TurnTarget
	Text                string
	DisplayText         string
	Attachments         []Attachment
	Mode                SubmissionMode
	newSessionWorkspace session.WorkspaceRef
	controlCommandEcho  string
	// localID correlates asynchronous TUI completion with the exact pending
	// composer entry. It is presentation-local and never crosses into Control.
	localID        uint64
	viewGeneration uint64
	requestContext context.Context
}

func cloneAttachments(items []Attachment) []Attachment {
	if len(items) == 0 {
		return nil
	}
	out := make([]Attachment, 0, len(items))
	for _, item := range items {
		name := strings.TrimSpace(item.Name)
		if name == "" && item.preparation == nil {
			continue
		}
		offset := max(item.Offset, 0)
		out = append(out, Attachment{Name: name, Offset: offset, preparation: item.preparation})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
