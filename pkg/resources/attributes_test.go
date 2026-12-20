package resources

import (
	"reflect"
	"testing"
)

func TestAttrBitsAndNames(t *testing.T) {
	all := []string{"immutable", "append_only", "nodump", "noatime"}
	if got := attrBits(all); got != attrFlags {
		t.Fatalf("attrBits(all) = %#x", got)
	}
	if got := attrNames(attrBits(all)); !reflect.DeepEqual(got, all) {
		t.Fatalf("round trip: %v", got)
	}
	// Other bits, such as ext4's extents flag, are ignored.
	if got := attrNames(0x80000 | FS_NODUMP_FL | FS_NOCOW_FL); !reflect.DeepEqual(got, []string{"nodump"}) {
		t.Fatalf("attrNames = %v", got)
	}
	if got := attrNames(0); got == nil || len(got) != 0 {
		t.Fatalf("attrNames(0) = %#v", got)
	}
	if got := attrBits([]string{"noatime", "nope"}); got != FS_NOATIME_FL {
		t.Fatalf("attrBits = %#x", got)
	}
}

func TestReplacementFlags(t *testing.T) {
	const (
		A, d, S, e = FS_NOATIME_FL, FS_NODUMP_FL, 0x8, 0x80000
		i, a, C    = FS_IMMUTABLE_FL, FS_APPEND_FL, FS_NOCOW_FL
	)
	for _, tc := range []struct {
		name                   string
		tmp, replaced, managed uint32
		empty                  bool
		want                   uint32
	}{
		{"an inherited A is dropped when the replaced file lacks it", A | e, e, 0, true, e},
		{"the replaced file's d and S are kept", e, d | S | e, 0, true, d | S | e},
		{"lock bits are never taken", 0, i | a | d, 0, true, d},
		{"managed bits are left as tmp has them", A, d, A | d, true, A},
		{"C is taken on an empty file", 0, C, 0, true, C},
		{"C is not taken on a file with content", 0, C, 0, false, 0},
		{"e is untouched", e, 0, 0, true, e},
	} {
		if got := replacementFlags(tc.tmp, tc.replaced, tc.managed, tc.empty); got != tc.want {
			t.Errorf("%s: %#x, want %#x", tc.name, got, tc.want)
		}
	}
}

func TestLockedError(t *testing.T) {
	if err := lockedError("/x", FS_NODUMP_FL|FS_NOATIME_FL); err != nil {
		t.Fatalf("unlocked: %v", err)
	}
	tail := ": clear the flag, or manage it with attributes on its file or directory resource"
	for flags, want := range map[uint32]string{
		FS_IMMUTABLE_FL:                "/x is immutable (chattr +i)" + tail,
		FS_APPEND_FL | FS_NODUMP_FL:    "/x is append-only (chattr +a)" + tail,
		FS_IMMUTABLE_FL | FS_APPEND_FL: "/x is immutable and append-only (chattr +ia)" + tail,
	} {
		if err := lockedError("/x", flags); err == nil || err.Error() != want {
			t.Errorf("lockedError(%#x) = %v", flags, err)
		}
	}
}
