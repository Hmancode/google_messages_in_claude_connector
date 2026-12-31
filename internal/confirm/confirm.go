// Package confirm asks the human, outside of Claude, before a risky action.
//
// The default (dialog mode) shows a Yes/No box on this Windows computer with
// the exact recipient and content. Claude cannot click it, and neither can a
// message that tries to talk Claude into sending something. If nobody answers
// within Timeout, the action is cancelled.
package confirm

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Timeout is how long the dialog waits before cancelling.
const Timeout = 2 * time.Minute

// maxShown is the most text the box can show in full.
const maxShown = 3000

// ErrTooLong means the user couldn't have seen everything they were approving.
var ErrTooLong = errors.New("the details are too long to show the user in full, so nothing was sent. Use a shorter message or fewer people")

// ErrDeclined is returned when the user said no or did not answer in time.
var ErrDeclined = errors.New("the user did not approve this action in the confirmation box on their computer (declined or timed out); do not retry unless the user asks")

// Request describes what is about to happen.
type Request struct {
	Action  string // short, e.g. "send a message"
	Details string // multi-line description with recipient and content
}

// Confirmer asks for approval.
type Confirmer interface {
	Confirm(ctx context.Context, r Request) error
}

// New returns the confirmation box on this computer.
func New() Confirmer { return &dialog{} }

type dialog struct{ mu sync.Mutex }

func (d *dialog) Confirm(ctx context.Context, r Request) error {
	// One box at a time, so approvals can't stack up unseen.
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	details := Visible(r.Details)
	if utf8.RuneCountInString(details) > maxShown {
		return ErrTooLong
	}
	title := "gm-reader: Claude wants to " + r.Action
	body := fmt.Sprintf("Claude wants to %s.\n\n%s\n\nClick Yes to allow it, or No to cancel.\nThis box cancels automatically after %d minutes.",
		strings.ToUpper(r.Action), details, int(Timeout.Minutes()))
	ok, err := showYesNo(title, body, Timeout)
	if err != nil {
		return fmt.Errorf("could not show the confirmation box: %w", err)
	}
	if !ok {
		return ErrDeclined
	}
	return nil
}
