package remote_test

import (
	"errors"
	"testing"

	"linux-file-look/internal/remote"
)

func TestErrReplaceUnsupportedSurvivesClassification(t *testing.T) {
	err := remote.Wrap(remote.KindOther, "replace", remote.ErrReplaceUnsupported)
	if !errors.Is(err, remote.ErrReplaceUnsupported) {
		t.Fatalf("classified error lost ErrReplaceUnsupported: %v", err)
	}
	if remote.KindOf(err) != remote.KindOther {
		t.Fatalf("KindOf = %q, want other", remote.KindOf(err))
	}
}
