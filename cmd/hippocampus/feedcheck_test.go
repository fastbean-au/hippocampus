package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"
)

// feedCheckPorts is how many consecutive ports scripts/feed-check.sh listens on from its base.
const feedCheckPorts = 4

// TestFeedCheckPortsAvoidTheEphemeralRanges: scripts/feed-check.sh starts two service processes on
// fixed ports, and the first one's outbound connections (its gateway dialling its own gRPC port,
// its pool and change-log listener dialling the database) are given local ports from the operating
// system's ephemeral range. A listening port inside that range can be taken by them before the
// second process binds it, which failed CI twice on :50162 after v0.56.0. Linux hands out
// 32768-60999 by default and macOS 49152-65535, so the script's ports must sit below both.
func TestFeedCheckPortsAvoidTheEphemeralRanges(t *testing.T) {
	script, err := os.ReadFile(filepath.Join("..", "..", "scripts", "feed-check.sh"))
	if err != nil {
		t.Fatalf("read scripts/feed-check.sh: %s", err)
	}

	match := regexp.MustCompile(`FEED_CHECK_PORT_BASE:-(\d+)`).FindSubmatch(script)

	if match == nil {
		t.Fatal("scripts/feed-check.sh no longer defaults FEED_CHECK_PORT_BASE; update this test to read its port base")
	}

	base, err := strconv.Atoi(string(match[1]))
	if err != nil {
		t.Fatalf("FEED_CHECK_PORT_BASE default %q: %s", match[1], err)
	}

	const lowestEphemeral = 32768 // Linux's default ip_local_port_range floor, the lower of the two

	if last := base + feedCheckPorts - 1; base < 1024 || last >= lowestEphemeral {
		t.Errorf(
			"scripts/feed-check.sh listens on %d-%d, which must lie in 1024-%d: above the privileged ports and below every default ephemeral range",
			base,
			last,
			lowestEphemeral-1,
		)
	}
}
