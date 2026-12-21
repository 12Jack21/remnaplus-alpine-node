package version

import (
	"fmt"
	"os"
	"strings"
)

// Version is the release version (overridable via -ldflags at build time).
var Version = "1.0.17"

// ContractVersion is the upstream @remnawave/node version reported to Panel as nodeVersion.
// Default must stay in sync with contract.version and contract-sync CI.
// Overridable via -ldflags at build time.
var ContractVersion = "2.8.0"

const releaseRepo = "12Jack21/remnaplus-alpine-node"

// ReportedNodeVersion returns the nodeVersion sent to Panel.
// Priority: NODE_CONTRACT_VERSION env > ContractVersion (build-time default).
// Mirrors upstream reading package.json version at bootstrap.
func ReportedNodeVersion() string {
	if v := strings.TrimSpace(os.Getenv("NODE_CONTRACT_VERSION")); v != "" {
		return v
	}
	return ContractVersion
}

// ReleaseTag returns the release tag reported to Panel (v-prefixed Version), or nil
// when Version is empty.
func ReleaseTag() *string {
	v := strings.TrimSpace(Version)
	if v == "" {
		return nil
	}
	if !strings.HasPrefix(v, "v") {
		v = "v" + v
	}
	return &v
}

func String() string {
	return fmt.Sprintf("remnaplus-alpine-node %s (contract %s)", Version, ReportedNodeVersion())
}

func ReleaseAssetURL(tag, arch string) string {
	return fmt.Sprintf(
		"https://github.com/%s/releases/download/%s/remnanode-lite_linux_%s.tar.gz",
		releaseRepo,
		tag,
		arch,
	)
}

func InstallScriptURL(tag, script string) string {
	return fmt.Sprintf(
		"https://raw.githubusercontent.com/%s/%s/scripts/%s",
		releaseRepo,
		tag,
		script,
	)
}
