package imap

import (
	"errors"
	"testing"

	"github.com/emersion/go-imap/v2"

	"mail/internal/domain"
)

func TestExpandSearchUIDsRejectsOversizedRange(t *testing.T) {
	var set imap.UIDSet
	set.AddRange(1, imap.UID(^uint32(0)))
	_, err := expandSearchUIDs(set)
	if !errors.Is(err, domain.ErrTooLarge) {
		t.Fatalf("oversized UID range error = %v, want ErrTooLarge", err)
	}
	ok, err := expandSearchUIDs(imap.UIDSet{{Start: 3, Stop: 5}})
	if err != nil || len(ok) != 3 || ok[0] != 3 || ok[2] != 5 {
		t.Fatalf("small UID range = %v err=%v", ok, err)
	}
}
