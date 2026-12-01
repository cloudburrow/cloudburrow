package install

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The darwin CLI runs wazero's compiled WebAssembly (Speech's whisper.cpp,
// rnnoise and AMR, OCR's Tesseract) from anonymous memory it makes
// executable without MAP_JIT. Signed with the hardened runtime and no
// entitlements, v0.10.0 was killed by the kernel (SIGKILL, Code Signature
// Invalid) on its first transcription. These hold the fix in place: the
// checked-in entitlements, the release passing them to codesign for the
// CLI, the signed CLIs running their WebAssembly before notarization, and
// CI running the same check under an ad-hoc hardened-runtime signature.
//
// GitHub's macOS runners are VMs with SIP disabled and do not enforce the
// hardened runtime (probe run 46625383249: an unentitled hardened binary
// got MAP_JIT and ran code from an anonymous RX page), so running the CLI
// there cannot show the entitlement is present. The signature itself is
// read back (codesign -d --entitlements, PlistBuddy) wherever it is made
// and from the archives that ship, and that is what fails without it.

// entitlementCheck reads the entitlement back from a signature: it must be
// present and true, not merely mentioned.
var entitlementCheck = regexp.MustCompile(`codesign -d --entitlements - --xml [^\n]*> "[^"\n]+"\n\s+\[ "\$\(/usr/libexec/PlistBuddy -c ["']Print :(?:\$\{key\}|com\.apple\.security\.cs\.allow-unsigned-executable-memory)["'] [^\n]*\)" = true \]`)

const entitlementsPath = "deploy/macos/cloudburrow.entitlements"

func TestMacOSEntitlementsAllowUnsignedExecutableMemoryOnly(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", entitlementsPath))
	if err != nil {
		t.Fatal(err)
	}
	body := regexp.MustCompile(`(?s)<!--.*?-->`).ReplaceAllString(string(raw), "")
	keys := regexp.MustCompile(`<key>([^<]+)</key>\s*<(true|false)/>`).FindAllStringSubmatch(body, -1)
	if len(keys) != 1 || keys[0][1] != "com.apple.security.cs.allow-unsigned-executable-memory" || keys[0][2] != "true" {
		t.Errorf("%s grants %v; want exactly com.apple.security.cs.allow-unsigned-executable-memory = true "+
			"(wazero maps its code without MAP_JIT, so allow-jit does not cover it; nothing else is needed)", entitlementsPath, keys)
	}
	if n := strings.Count(body, "<key>"); n != 1 {
		t.Errorf("%s has %d keys, want 1", entitlementsPath, n)
	}
}

func TestReleaseSignsTheCLIWithTheEntitlements(t *testing.T) {
	sign := job(t, releaseJobs(t), "sign-macos")
	// Read back after signing, and again from the re-packaged archives.
	if n := len(entitlementCheck.FindAllString(sign, -1)); n < 2 {
		t.Errorf("sign-macos reads the entitlement back from %d signatures, want the signed CLIs and the shipped archives' (2)", n)
	}
	repack := sign[strings.Index(sign, "name: Re-package the signed archives"):]
	if !entitlementCheck.MatchString(repack) || !strings.Contains(repack, `tar -xzf "${archive}"`) {
		t.Error("sign-macos does not check the entitlement in the archives it ships")
	}
	for _, want := range []string{
		`codesign --force --options runtime --sign - "${RUNNER_TEMP}/cb-bare"`,
		"::notice::this runner does not enforce the hardened runtime",
		"sparse-checkout: deploy/macos",
		"entitlements=src/" + entitlementsPath,
		`plutil -lint "${entitlements}"`,
		"com.apple.security.cs.allow-unsigned-executable-memory",
	} {
		if !strings.Contains(sign, want) {
			t.Errorf("sign-macos does not contain %q", want)
		}
	}
	// The loop that signs the CLI passes the entitlements to codesign.
	cli := regexp.MustCompile(`(?m)^\s+for bin in work/\*/cloudburrow; do\n\s+codesign [^\n]*--options runtime[^\n]*--entitlements "\$\{entitlements\}"[^\n]*"\$\{bin\}"$`)
	if !cli.MatchString(sign) {
		t.Error("sign-macos does not sign work/*/cloudburrow with --entitlements \"${entitlements}\" and the hardened runtime")
	}
	// Every codesign that signs the CLI carries them: no later re-sign
	// without them.
	for _, line := range strings.Split(sign, "\n") {
		if strings.Contains(line, "codesign --force") && strings.Contains(line, "work/*/cloudburrow") && !strings.Contains(line, "--entitlements") {
			t.Errorf("sign-macos signs the CLI without the entitlements: %s", strings.TrimSpace(line))
		}
	}

	// The signed CLIs run their WebAssembly after signing and before
	// notarization.
	selftest := -1
	if m := regexp.MustCompile(`for bin in work/\*_darwin_arm64/cloudburrow; do\n\s+"\$\{bin\}" selftest wasm\n`).FindStringIndex(sign); m != nil {
		selftest = m[0]
	}
	signed := strings.Index(sign, "name: Sign the darwin binaries")
	notarize := strings.Index(sign, "name: Notarize")
	if selftest < 0 || signed < 0 || notarize < 0 || !(signed < selftest && selftest < notarize) {
		t.Errorf("sign-macos does not run the arm64 CLI's `selftest wasm` between signing and notarizing (at %d, %d, %d)", signed, selftest, notarize)
	}
	if !strings.Contains(sign, `for bin in work/*_darwin_amd64/cloudburrow; do arch -x86_64 "${bin}" selftest wasm; done`) {
		t.Error("sign-macos does not run the amd64 CLI's self-test under Rosetta")
	}
}

func TestCIRunsTheSelfTestUnderTheHardenedRuntime(t *testing.T) {
	ci := job(t, workflowJobs(t, filepath.Join("..", "..", ".github", "workflows", "ci.yml")), "build-macos")
	for _, want := range []string{
		"codesign --force --options runtime --entitlements " + entitlementsPath + " --sign -",
		"codesign --force --options runtime --sign -",
		`"$RUNNER_TEMP/cb-entitled" selftest wasm`,
		`if "$RUNNER_TEMP/cb-bare" selftest wasm > /dev/null; then`,
		"::notice::this runner does not enforce the hardened runtime",
		"key=com.apple.security.cs.allow-unsigned-executable-memory",
	} {
		if !strings.Contains(ci, want) {
			t.Errorf("ci.yml's build-macos does not contain %q", want)
		}
	}
	if !entitlementCheck.MatchString(ci) {
		t.Error("ci.yml's build-macos does not read the entitlement back from the signed CLI")
	}
	// A runner that does not kill the unentitled copy is reported, never
	// an error by itself: the signature check above is what must fail.
	if strings.Contains(ci, "the self-test no longer detects a missing entitlement") {
		t.Error("ci.yml's build-macos still fails when the runner does not enforce the hardened runtime")
	}
	if !regexp.MustCompile(`(?m)^    timeout-minutes: ([1-9]|1[0-5])$`).MatchString(ci) {
		t.Error("ci.yml's build-macos runs longer than 15 minutes")
	}
}
