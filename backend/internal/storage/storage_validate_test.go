package storage

import "testing"

func TestConfigValidateSSRFAndIPv6(t *testing.T) {
	badEndpoints := []string{
		"http://169.254.169.254",
		"http://169.254.169.254:80",
		"http://[fd00:ec2::254]",
		"http://[fe80::1]:9000",
		"http://100.100.100.200",
		"http://metadata.google.internal",
		"http://metadata.google.internal.",
		"https://minio.local:99999",
		"https://minio.local:0",
		"https://minio.local/path",
		"https://minio.local?q=1",
		"https://user:pass@minio.local",
	}
	for _, ep := range badEndpoints {
		cfg := Config{
			Platform:  PlatformS3,
			Endpoint:  ep,
			Bucket:    "my-backups",
			AccessKey: "ak",
			SecretKey: "sk",
		}
		if err := cfg.Validate(); err == nil {
			t.Errorf("Validate accepted forbidden/invalid endpoint %q", ep)
		}
	}

	goodEndpoints := []string{
		"http://127.0.0.1:9000",
		"http://[::1]:9000",
		"http://192.168.1.50:9000",
		"http://minio:9000",
		"https://acct.r2.cloudflarestorage.com",
	}
	for _, ep := range goodEndpoints {
		cfg := Config{
			Platform:  PlatformS3,
			Endpoint:  ep,
			Bucket:    "my-backups",
			AccessKey: "ak",
			SecretKey: "sk",
		}
		if err := cfg.Validate(); err != nil {
			t.Errorf("Validate rejected legal endpoint %q: %v", ep, err)
		}
	}
}

func TestPartSizeForScalesBeyond156GiB(t *testing.T) {
	if got := partSizeFor(100 << 20); got != 16<<20 {
		t.Fatalf("small upload partSize = %d, want 16 MiB", got)
	}
	// 500 GiB requires > 50 MiB parts to stay within 9,999 parts, aligned to 5 MiB.
	const size500GiB = int64(500) << 30
	ps := partSizeFor(size500GiB)
	if ps%(5<<20) != 0 {
		t.Fatalf("partSize %d not aligned to 5 MiB", ps)
	}
	if size500GiB/ps >= 10000 {
		t.Fatalf("partSize %d would exceed 10,000 parts for 500 GiB", ps)
	}
}
