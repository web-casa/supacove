package storage

import "testing"

func TestManagedKeyNamespaceExtensions(t *testing.T) {
	cfg := Config{Prefix: "prod/"}
	if got := cfg.BackupKey("u1"); got != "prod/backups/u1.dump.age" {
		t.Fatalf("BackupKey = %q", got)
	}
	if got := cfg.BackupKeyForFormat("u1", ArchiveFormatDirectoryTar); got != "prod/backups/u1.dir.tar.age" {
		t.Fatalf("BackupKeyForFormat(directory_tar) = %q", got)
	}
	if got := cfg.GlobalsKey("u1"); got != "prod/backups/u1.globals.sql.age" {
		t.Fatalf("GlobalsKey = %q", got)
	}

	valid := []string{
		"prod/backups/u1.dump.age",
		"prod/backups/u1.dir.tar.age",
		"prod/backups/u1.globals.sql.age",
		"prod/backups/u1.manifest.json",
		"prod/diagnostic/0123456789abcdef/canary.txt",
	}
	for _, k := range valid {
		if err := ValidateManagedKey(cfg.Prefix, k); err != nil {
			t.Errorf("valid managed key rejected %q: %v", k, err)
		}
	}

	invalid := []string{
		"prod/backups/u1.tar.age",
		"prod/backups/u1.globals.sql",
		"prod/backups/u1.dump.age.tmp",
		"prod/backups/../u1.dump.age",
		"other/backups/u1.dump.age",
	}
	for _, k := range invalid {
		if err := ValidateManagedKey(cfg.Prefix, k); err == nil {
			t.Errorf("invalid managed key accepted: %q", k)
		}
	}
}
