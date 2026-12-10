package netguard

import (
	"net"
	"testing"
)

func TestCheck(t *testing.T) {
	allowed := []string{
		"93.184.216.34",                      // public v4
		"2606:2800:220:1:248:1893:25c8:1946", // public v6
		"127.0.0.1",                          // loopback: LAN/self receivers are legal
		"::1",                                // IPv6 loopback
		"192.168.1.10",                       // private v4: LAN receivers are legal
		"10.0.0.5",                           // private v4
		"fd00::5",                            // private v6 (NOT the AWS metadata address)
	}
	for _, s := range allowed {
		if err := Check(net.ParseIP(s)); err != nil {
			t.Errorf("Check(%s) refused a legal target: %v", s, err)
		}
	}

	if err := Check(nil); err == nil {
		t.Error("Check(nil) must fail closed")
	}

	refused := []string{
		"169.254.169.254",          // IMDSv4
		"::ffff:169.254.169.254",   // v4-mapped IMDSv4
		"::169.254.169.254",        // IPv4-compatible IMDSv4
		"::ffff:0:169.254.169.254", // IPv4-translated IMDSv4
		"2002:a9fe:a9fe::1",        // 6to4 IMDSv4
		"100.100.100.200",          // Alibaba Cloud IMDSv4
		"fe80::1",                  // link-local unicast
		"ff02::1",                  // link-local multicast
		"fd00:ec2::254",            // AWS IMDSv6
		"64:ff9b::a9fe:a9fe",       // NAT64/WKP encoding of IMDSv4
		"64:ff9b:1::a9fe:a9fe",     // low-32-bit heuristic local NAT64 encoding
		"64:ff9b:1:a9fe:a9:fe00::", // RFC 6052 /48 encoding of 169.254.169.254
		"64:ff9b:1:a9:fe:a9fe::",   // RFC 6052 /56 encoding of 169.254.169.254
		"64:ff9b:1:0:a9:fea9:fe00:0",
	}
	for _, s := range refused {
		if err := Check(net.ParseIP(s)); err == nil {
			t.Errorf("Check(%s) allowed a forbidden target", s)
		}
	}
}

func TestCheckHostAndDialControl(t *testing.T) {
	for _, host := range []string{
		"metadata.google.internal",
		"metadata.google.internal.",
		"METADATA.GOOGLE.INTERNAL..",
		"metadata.goog",
		"169.254.169.254",
		"[fe80::1]",
		"[fd00:ec2::254]",
		"100.100.100.200",
	} {
		if err := CheckHost(host); err == nil {
			t.Errorf("CheckHost(%q) should have been refused", host)
		}
	}
	for _, host := range []string{"127.0.0.1", "[::1]", "minio", "example.com"} {
		if err := CheckHost(host); err != nil {
			t.Errorf("CheckHost(%q) refused legal host: %v", host, err)
		}
	}

	if err := DialControl("tcp", "not-host-port", nil); err == nil {
		t.Error("DialControl must fail closed on malformed address")
	}
	if err := DialControl("tcp", "example.com:443", nil); err == nil {
		t.Error("DialControl must fail closed on non-IP host")
	}
	if err := DialControl("tcp", "169.254.169.254:80", nil); err == nil {
		t.Error("DialControl must refuse IMDS")
	}
	if err := DialControl("tcp", "[fe80::1%eth0]:80", nil); err == nil {
		t.Error("DialControl must refuse zoned link-local IPv6")
	}
	if err := DialControl("tcp", "127.0.0.1:9000", nil); err != nil {
		t.Errorf("DialControl refused loopback: %v", err)
	}
}
