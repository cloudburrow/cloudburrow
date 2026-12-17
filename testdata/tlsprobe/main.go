// Command tlsprobe is a Valkey client that verifies its server's
// certificate in full, as go-redis does by default (#3138): it dials addr
// over TLS, checks the certificate's chain against the PEM CA in -ca and
// its names against -name (default: addr's host, an IP address checked
// against the certificate's IP SANs), and prints the server's CLUSTER MYID.
//
// The Memorystore image's valkey-cli checks the chain but not the names,
// so a test that must see a name refused runs this in a pod instead.
//
//	tlsprobe -ca ca.pem [-name host] host:port
package main

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"flag"
	"fmt"
	"net"
	"os"
	"strings"
	"time"
)

func main() {
	caFile := flag.String("ca", "", "PEM file of the CA the server's certificate must chain to")
	name := flag.String("name", "", "the name the certificate must be valid for (default: addr's host)")
	flag.Parse()
	if flag.NArg() != 1 || *caFile == "" {
		fmt.Fprintln(os.Stderr, "usage: tlsprobe -ca ca.pem [-name host] host:port")
		os.Exit(2)
	}
	id, err := probe(*caFile, *name, flag.Arg(0))
	if err != nil {
		fmt.Fprintln(os.Stderr, "tlsprobe:", err)
		os.Exit(1)
	}
	fmt.Println(id)
}

func probe(caFile, name, addr string) (string, error) {
	pem, err := os.ReadFile(caFile)
	if err != nil {
		return "", err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return "", fmt.Errorf("%s holds no PEM certificate", caFile)
	}
	if name == "" {
		if name, _, err = net.SplitHostPort(addr); err != nil {
			return "", err
		}
	}
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", addr,
		&tls.Config{RootCAs: roots, ServerName: name, MinVersion: tls.VersionTLS12})
	if err != nil {
		return "", err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Write([]byte("*2\r\n$7\r\nCLUSTER\r\n$4\r\nMYID\r\n")); err != nil {
		return "", err
	}
	r := bufio.NewReader(conn)
	head, err := r.ReadString('\n')
	if err != nil {
		return "", err
	}
	if !strings.HasPrefix(head, "$") {
		return "", fmt.Errorf("CLUSTER MYID: %q", strings.TrimSpace(head))
	}
	id, err := r.ReadString('\n')
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(id), nil
}
