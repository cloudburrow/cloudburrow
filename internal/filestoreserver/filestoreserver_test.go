package filestoreserver

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/service/filestore"
)

func TestConfigServesTheSharesAsFilestoreClientsMountThem(t *testing.T) {
	conf := Config(filestore.Spec{Shares: []filestore.Share{{Name: "vol1"}}})
	for _, want := range []string{"Protocols = 3;", "Mount_Path_Pseudo = true;", "Enable_UDP = false;",
		"Path = /export/fs/vol1/data;", "Pseudo = /vol1;", "Access_Type = RW;", "Squash = No_Root_Squash;"} {
		if !strings.Contains(conf, want) {
			t.Errorf("config lacks %q:\n%s", want, conf)
		}
	}
	conf = Config(filestore.Spec{NFSv41: true, Shares: []filestore.Share{{Name: "data", Exports: []filestore.Export{
		{IPRanges: []string{"10.0.0.0/24", "172.18.0.5"}, ReadOnly: true, RootSquash: true, AnonUID: 1000, AnonGID: 1001}}}}})
	for _, want := range []string{"Protocols = 3, 4;", "Access_Type = None;", "Clients = 10.0.0.0/24, 172.18.0.5;",
		"Access_Type = RO;", "Squash = Root_Squash;", "Anonymous_Uid = 1000;", "Anonymous_Gid = 1001;"} {
		if !strings.Contains(conf, want) {
			t.Errorf("config lacks %q:\n%s", want, conf)
		}
	}
}

// TestServerPortsAreFilestoresAndNeverEphemeral3004: the server listens
// on the ports Google's firewall guide names (111, 2046, 2049, 2050, 4045),
// each fixed and below Linux's ephemeral range. NLM on 32803, inside that
// range, was sometimes held by another socket of the server's network
// namespace when NFS-Ganesha bound it, and the server exited at start.
func TestServerPortsAreFilestoresAndNeverEphemeral3004(t *testing.T) {
	const ephemeralLow = 32768 // net.ipv4.ip_local_port_range's default low end
	google := map[int]bool{111: true, 2046: true, 2049: true, 2050: true, 4045: true}
	ports := map[string]int{"rpcbind": RPCBindPort, "statd": StatdPort, "nfs": NFSPort, "mountd": MountdPort, "nlm": NLMPort}
	for name, p := range ports {
		if !google[p] {
			t.Errorf("%s on %d, not one of Filestore's ports", name, p)
		}
		if p >= ephemeralLow {
			t.Errorf("%s on %d, inside the ephemeral range", name, p)
		}
	}
	conf := Config(filestore.Spec{NFSv41: true, Shares: []filestore.Share{{Name: "vol1"}}})
	for _, want := range []string{fmt.Sprintf("NFS_Port = %d;", NFSPort), fmt.Sprintf("MNT_Port = %d;", MountdPort),
		fmt.Sprintf("NLM_Port = %d;", NLMPort), "Enable_RQUOTA = false;"} {
		if !strings.Contains(conf, want) {
			t.Errorf("config lacks %q:\n%s", want, conf)
		}
	}
	// Every port the configuration names is fixed and outside the range.
	for _, m := range regexp.MustCompile(`(?m)^\s*(\w+_Port) = (\d+);`).FindAllStringSubmatch(conf, -1) {
		if p, _ := strconv.Atoi(m[2]); p == 0 || p >= ephemeralLow {
			t.Errorf("%s = %s: not a fixed port below %d", m[1], m[2], ephemeralLow)
		}
	}
	if want := fmt.Sprintf("rpc.statd --no-notify -p %d\n", StatdPort); !strings.Contains(string(entrypoint), want) {
		t.Errorf("the entrypoint does not start the status monitor on %d (%q)", StatdPort, want)
	}
}

func TestPickIPTakesAFreeAddressInTheTopQuarter(t *testing.T) {
	ip, err := pickIP([]string{"fc00::/64", "172.26.0.0/16"}, "fs-abc", map[string]bool{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(ip, "172.26.") {
		t.Fatalf("ip = %s", ip)
	}
	var b3 int
	if _, err := fmtSscan(ip, &b3); err != nil || b3 < 192 {
		t.Fatalf("ip %s is not in the top quarter", ip)
	}
	again, _ := pickIP([]string{"172.26.0.0/16"}, "fs-abc", map[string]bool{ip: true})
	if again == ip || again == "" {
		t.Fatalf("a used address was picked again: %s", again)
	}
	if _, err := pickIP([]string{"fc00::/64"}, "k", nil); err == nil {
		t.Fatal("no IPv4 subnet was accepted")
	}
}

func fmtSscan(ip string, third *int) (int, error) {
	parts := strings.Split(ip, ".")
	n := 0
	for _, c := range parts[2] {
		n = n*10 + int(c-'0')
	}
	*third = n
	return 1, nil
}

func TestNamesAreCheckedBeforeTheyReachAShell(t *testing.T) {
	for _, bad := range []string{"a;b", "../x", "a b", ""} {
		if checkNames(bad, "fs-01") == nil {
			t.Errorf("share %q accepted", bad)
		}
	}
	if checkNames("vol1", "fs-0a", "snap-$(x)") == nil {
		t.Error("a bad key was accepted")
	}
}

func TestRulesSendEachAddressOnToItsServer(t *testing.T) {
	got := Rules(map[string]string{"10.0.0.2": "172.18.200.7", "10.0.1.2": "172.18.200.9"})
	want := "*nat\n:CLOUDBURROW-FILESTORE - [0:0]\n" +
		"-A CLOUDBURROW-FILESTORE -d 10.0.0.2/32 -j DNAT --to-destination 172.18.200.7\n" +
		"-A CLOUDBURROW-FILESTORE -d 10.0.1.2/32 -j DNAT --to-destination 172.18.200.9\nCOMMIT\n"
	if got != want {
		t.Fatalf("Rules = %q, want %q", got, want)
	}
	for c, want := range map[string]bool{"cloudburrow-x": true, "cloudburrow-x-gke-0a1b2c3d": true, "cloudburrow-x-gke-zz": false, "cloudburrow-xy": false, "cloudburrow-y-gke-0a1b2c3d": false} {
		if ownCluster("cloudburrow-x", c) != want {
			t.Errorf("ownCluster(%q) = %v", c, !want)
		}
	}
}

func TestEncryptedBackupsOpenOnlyWithTheirKeyAndWhole(t *testing.T) {
	dek := make([]byte, 32)
	dek[0] = 7
	plain := strings.Repeat("filestore backup ", 9000) // more than two chunks
	var buf strings.Builder
	w, err := newSealingWriter(&buf, dek)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte(plain)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	sealed := buf.String()
	if strings.Contains(sealed, "filestore backup") {
		t.Fatal("the backup is in the clear")
	}
	read := func(s string, key []byte) (string, error) {
		r, err := newOpeningReader(strings.NewReader(s), key)
		if err != nil {
			return "", err
		}
		b, err := io.ReadAll(r)
		return string(b), err
	}
	if got, err := read(sealed, dek); err != nil || got != plain {
		t.Fatalf("round trip: %v (%d bytes)", err, len(got))
	}
	other := make([]byte, 32)
	if _, err := read(sealed, other); err == nil {
		t.Fatal("another key opened the backup")
	}
	if _, err := read(sealed[:len(sealed)-chunkSize/2], dek); err == nil {
		t.Fatal("a cut backup opened")
	}
	// Each backup has a salt of its own (#2321): one data key, a vault's,
	// seals the same files differently, and never reuses a chunk key.
	if !strings.HasPrefix(sealed, string(sealMagic)) {
		t.Fatalf("the backup starts %q", sealed[:8])
	}
	var again strings.Builder
	w2, _ := newSealingWriter(&again, dek)
	_, _ = w2.Write([]byte(plain))
	_ = w2.Close()
	if again.String()[8:8+saltSize] == sealed[8:8+saltSize] || again.String()[8+saltSize:8+saltSize+64] == sealed[8+saltSize:8+saltSize+64] {
		t.Fatal("two backups with one data key share a salt or a ciphertext")
	}
	if got, err := read(again.String(), dek); err != nil || got != plain {
		t.Fatalf("the second backup: %v", err)
	}
	// A backup written before the salt still opens.
	aead, _ := gcmOf(dek)
	v1 := string(sealMagicV1) + string(binary.BigEndian.AppendUint32(nil, uint32(len(plain[:100])+aead.Overhead()))) +
		string(aead.Seal(nil, nonce(0, true), []byte(plain[:100]), nil))
	if got, err := read(v1, dek); err != nil || got != plain[:100] {
		t.Fatalf("a CBFSENC1 backup: %q, %v", got, err)
	}
}

// A node killed while a process waits on an NFS server, which an exec can
// no longer join, may still mount the address, so its tombstone stays; a
// node Docker reports stopped or gone mounts nothing.
func TestAStuckNodeStillMountsItsShares(t *testing.T) {
	for msg, want := range map[string]bool{
		"docker exec -i: exit status 127: ":                                          true,
		"OCI runtime exec failed: error executing setns process: exit status 1":      true,
		"Error response from daemon: container 5c4e4d391bae is not running":          false,
		"Error response from daemon: No such container: cloudburrow-ci-gke-1-5044-1": false,
	} {
		if got := stuckNode(errors.New(msg)); got != want {
			t.Errorf("stuckNode(%q) = %v, want %v", msg, got, want)
		}
	}
}
