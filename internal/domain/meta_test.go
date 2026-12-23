package domain

import (
	"reflect"
	"testing"
)

func TestProgressMetaKeysKeepPersistedFormat(t *testing.T) {
	tests := []struct {
		name string
		got  string
		want string
	}{
		{"offline archive", OfflineArchiveStateMetaKey("mb_1"), "offline.archive.state.mb_1"},
		{"header index", HeaderIndexStateMetaKey("mb_1"), "header.index.state.mb_1"},
		{"sync init due", SyncInitDueMetaKey("mb_1"), "sync.initdue.mb_1"},
	}
	for _, tc := range tests {
		if tc.got != tc.want {
			t.Fatalf("%s meta key = %q, want %q", tc.name, tc.got, tc.want)
		}
	}
	wantPrefixes := []string{
		"offline.archive.state.",
		"header.index.state.",
		"sync.initdue.",
	}
	if got := ProgressMetaPrefixes(); !reflect.DeepEqual(got, wantPrefixes) {
		t.Fatalf("ProgressMetaPrefixes() = %#v, want %#v", got, wantPrefixes)
	}
}
