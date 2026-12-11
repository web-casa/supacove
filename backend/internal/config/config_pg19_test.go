package config

import "testing"

func TestValidateDumpCompress(t *testing.T) {
	valid := []string{
		"",
		"gzip",
		"gzip:1",
		"gzip:6",
		"gzip:9",
		"lz4",
		"lz4:0",
		"lz4:1",
		"lz4:12",
		"zstd",
		"zstd:1",
		"zstd:3",
		"zstd:22",
		"zstd:long",
		"zstd:level=3",
		"zstd:level=3,long",
		"zstd:level=19,long",
	}
	for _, v := range valid {
		if err := ValidateDumpCompress(v); err != nil {
			t.Errorf("ValidateDumpCompress(%q) unexpected error: %v", v, err)
		}
	}

	invalid := []string{
		"none",
		"none:0",
		"gzip:0",
		"gzip:10",
		"gzip:-1",
		"lz4:13",
		"zstd:0",
		"zstd:23",
		"zstd,long",
		"zstd:3,long",
		"zstd:3,workers=4",
		"gzip,long",
		"--compress=zstd",
		"zstd;id",
		"zstd 3",
		"bzip2",
	}
	for _, v := range invalid {
		if err := ValidateDumpCompress(v); err == nil {
			t.Errorf("ValidateDumpCompress(%q) succeeded, want error", v)
		}
	}
}

func TestLoadDumpOptions(t *testing.T) {
	t.Setenv("SB_DATA_DIR", t.TempDir())
	t.Setenv("SB_DUMP_COMPRESS", "zstd:level=3,long")
	t.Setenv("SB_DUMP_STATISTICS", "1")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.DumpCompress != "zstd:level=3,long" {
		t.Fatalf("DumpCompress = %q, want zstd:level=3,long", cfg.DumpCompress)
	}
	if !cfg.DumpStatistics {
		t.Fatal("DumpStatistics = false, want true")
	}

	t.Setenv("SB_DUMP_COMPRESS", "none")
	if _, err := Load(); err == nil {
		t.Fatal("Load accepted SB_DUMP_COMPRESS=none, want error")
	}
}
