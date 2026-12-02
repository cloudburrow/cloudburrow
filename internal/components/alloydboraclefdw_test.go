package components

import (
	"regexp"
	"strings"
	"testing"
)

// TestAlloyDBOracleFDWBuild (#2316): the oracle_fdw image's build
// arguments pin Instant Client 21 on amd64 and 19 on arm64 (Google's N2
// and C4A clients), Basic and SDK, each by Oracle's address and SHA256,
// and oracle_fdw 2.9.0's archive by hash; the Dockerfile checks every
// download against its hash and fetches nothing else; the tag follows the
// base and the pins. Nothing is built or downloaded here.
func TestAlloyDBOracleFDWBuild(t *testing.T) {
	if _, _, ok := AlloyDBOracleFDWBuild("POSTGRES_16", ""); ok {
		t.Error("a build with no base")
	}
	if _, _, ok := AlloyDBOracleFDWBuild("MYSQL_8_0", "x"); ok {
		t.Error("a build for a version AlloyDB does not serve")
	}
	hash := regexp.MustCompile(`^[0-9a-f]{64}$`)
	for arch, want := range map[string]string{"amd64": "21.", "arm64": "19."} {
		r := AlloyDBInstantClient[arch]
		if !strings.HasPrefix(r.Version, want) {
			t.Errorf("%s: Instant Client %s, want %sx", arch, r.Version, want)
		}
		for _, z := range []InstantClientZip{r.Basic, r.SDK} {
			if !strings.HasPrefix(z.URL, "https://download.oracle.com/otn_software/linux/instantclient/") || !strings.Contains(z.URL, r.Version) ||
				!hash.MatchString(z.SHA256) {
				t.Errorf("%s: %+v is not pinned to Oracle's address and a SHA256", arch, z)
			}
		}
		if !strings.Contains(r.Basic.URL, "instantclient-basic-") || !strings.Contains(r.SDK.URL, "instantclient-sdk-") {
			t.Errorf("%s: %+v", arch, r)
		}
	}
	base := "dev.local/cloudburrow-alloydb-postgres:18-ext-postgis3.6.4-abc"
	tag, args, ok := AlloyDBOracleFDWBuild("POSTGRES_18", base)
	if !ok || !strings.HasPrefix(tag, "dev.local/cloudburrow-alloydb-postgres:18-oraclefdw1.2-") {
		t.Fatalf("tag %q %v", tag, ok)
	}
	all := strings.Join(args, "\n")
	for _, want := range []string{"BASE=" + base,
		"ORACLE_IC_AMD64=basic=" + AlloyDBInstantClient["amd64"].Basic.URL + "@" + AlloyDBInstantClient["amd64"].Basic.SHA256 +
			" sdk=" + AlloyDBInstantClient["amd64"].SDK.URL + "@" + AlloyDBInstantClient["amd64"].SDK.SHA256,
		"ORACLE_IC_ARM64=basic=" + AlloyDBInstantClient["arm64"].Basic.URL + "@" + AlloyDBInstantClient["arm64"].Basic.SHA256,
		"ORACLE_FDW_URL=https://github.com/laurenz/oracle_fdw/archive/refs/tags/ORACLE_FDW_2_9_0.tar.gz",
		"ORACLE_FDW_SHA256=e4392ad019994461d4278d6580398890aeb5250488815b97feca5e51e2523d97"} {
		if !strings.Contains(all, want) {
			t.Errorf("build args lack %q", want)
		}
	}
	if other, _, _ := AlloyDBOracleFDWBuild("POSTGRES_18", base+"x"); other == tag {
		t.Error("the tag does not follow the base")
	}
	if again, _, _ := AlloyDBOracleFDWBuild("POSTGRES_18", base); again != tag {
		t.Error("the tag is not stable")
	}
	df := AlloyDBOracleFDWDockerfile
	if n := strings.Count(df, "wget "); n != 2 || strings.Count(df, "sha256sum -c -") != 2 {
		t.Errorf("the Dockerfile downloads %d times; want Instant Client's ZIPs and oracle_fdw's archive, each hash-checked", n)
	}
	if regexp.MustCompile(`https?://`).MatchString(df) {
		t.Error("the Dockerfile names an address of its own; every download is a pinned build argument")
	}
	for _, want := range []string{"gcompat", "-lgcompat -lclntsh", "trusted = true", "default_version = '1.2'", `rm -rf /tmp/oracle_fdw "$home/sdk"`} {
		if !strings.Contains(df, want) {
			t.Errorf("the Dockerfile lacks %q", want)
		}
	}
	if AlloyDBOracleFDWVersion != "1.2" {
		t.Errorf("oracle_fdw %s, want Google's 1.2", AlloyDBOracleFDWVersion)
	}
}
