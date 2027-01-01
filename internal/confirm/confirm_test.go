package confirm

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestBoxRefusesWhatItCantShow(t *testing.T) {
	err := New().Confirm(context.Background(), Request{Action: "send", Details: strings.Repeat("a", maxShown+1)})
	if !errors.Is(err, ErrTooLong) {
		t.Fatalf("got %v", err)
	}
}
