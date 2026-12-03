// Command kafkaprobe is a Kafka client for the Managed Service for Apache
// Kafka tests (#2358 round 5): run on a VM, it connects with franz-go to
// -bootstrap over SASL_SSL (OAUTHBEARER with the token in the file -token,
// the CA in the file -ca), resolving the bootstrap and broker names as the
// VM does, produces -value to -topic and reads it back, then prints
// "ok VALUE"; on failure it prints the error and exits 1.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"flag"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/sasl/oauth"
)

func main() {
	bootstrap := flag.String("bootstrap", "", "the cluster's bootstrap address, host:9092")
	caFile := flag.String("ca", "", "the brokers' CA, PEM")
	tokenFile := flag.String("token", "", "the OAUTHBEARER token")
	topic := flag.String("topic", "", "the topic to produce to and read")
	value := flag.String("value", "probe", "the record's value")
	flag.Parse()
	if err := run(*bootstrap, *caFile, *tokenFile, *topic, *value); err != nil {
		fmt.Println("error:", err)
		os.Exit(1)
	}
	fmt.Println("ok", *value)
}

func run(bootstrap, caFile, tokenFile, topic, value string) error {
	pem, err := os.ReadFile(caFile)
	if err != nil {
		return err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return fmt.Errorf("%s holds no certificate", caFile)
	}
	tok, err := os.ReadFile(tokenFile)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cl, err := kgo.NewClient(kgo.SeedBrokers(bootstrap),
		kgo.Dialer((&tls.Dialer{NetDialer: &net.Dialer{Timeout: 10 * time.Second},
			Config: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}).DialContext),
		kgo.SASL(oauth.Auth{Token: strings.TrimSpace(string(tok))}.AsMechanism()),
		kgo.AllowAutoTopicCreation(), kgo.DefaultProduceTopic(topic),
		kgo.ConsumeTopics(topic), kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()))
	if err != nil {
		return err
	}
	defer cl.Close()
	if err := cl.ProduceSync(ctx, &kgo.Record{Value: []byte(value)}).FirstErr(); err != nil {
		return fmt.Errorf("produce: %w", err)
	}
	for ctx.Err() == nil {
		fs := cl.PollFetches(ctx)
		if errs := fs.Errors(); len(errs) > 0 && ctx.Err() == nil {
			return fmt.Errorf("fetch: %v", errs[0].Err)
		}
		for _, r := range fs.Records() {
			if string(r.Value) == value {
				return nil
			}
		}
	}
	return fmt.Errorf("the record was not read back: %w", ctx.Err())
}
