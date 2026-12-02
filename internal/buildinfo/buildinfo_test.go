package buildinfo

import "testing"

func TestDefaults(t *testing.T) {
	if Version() != "0.1.0-dev" || Revision() != "unknown" {
		t.Fatalf("default metadata = %q, %q", Version(), Revision())
	}
	if got := String("yesi"); got != "yesi 0.1.0-dev (revision: unknown)\n" {
		t.Fatalf("String = %q", got)
	}
}

func TestStringWithExplicitMetadata(t *testing.T) {
	oldVersion, oldRevision := version, revision
	t.Cleanup(func() { version, revision = oldVersion, oldRevision })
	version = "1.4.2"
	revision = "0123456789abcdef0123456789abcdef01234567"
	if got := String("yesid"); got != "yesid 1.4.2 (revision: 0123456789abcdef0123456789abcdef01234567)\n" {
		t.Fatalf("String = %q", got)
	}
}
