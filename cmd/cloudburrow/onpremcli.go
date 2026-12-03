package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/cloudburrow/cloudburrow/internal/config"
)

// onPremUsage is `cloudburrow onprem`'s usage.
const onPremUsage = `Usage: cloudburrow onprem list|get <site>|apply -f <file>|delete <site> [flags]

On-premises sites (#2383): local networks, each behind a VPN router, that
Cloud VPN tunnels and Interconnect VLAN attachments reach without leaving
the machine. A site's file is JSON:

  {"name": "branch", "interfaces": ["198.51.100.10"], "network": "192.168.50.0/24",
   "asn": 65010, "tunnels": [{"name": "t0", "peerIp": "<HA VPN interface address>",
   "sharedSecret": "...", "insideIp": "169.254.10.2/30",
   "bgpPeerIp": "169.254.10.1", "bgpPeerAsn": 64514}],
   "hosts": [{"name": "db", "ip": "192.168.50.10"}]}

An external VPN gateway whose interface is one of the site's interfaces
reaches its router. A site can also end Cloud Interconnect VLAN
attachments, and be cross-connected to Dedicated connections:

  "crossConnects": ["projects/P/global/interconnects/ic"],
  "attachments": [{"name": "a0", "attachment":
   "projects/P/regions/us-central1/interconnectAttachments/a0", "vlan": 100,
   "insideIp": "169.254.40.2/29", "cloudRouterIp": "169.254.40.1",
   "bgpPeerAsn": 64514}]

See docs/compute.md, "On-premises sites".

  list           the sites and their tunnels' state
  get <site>     one site as JSON, with its tunnels, sessions and routes
  apply -f FILE  create or replace the site FILE describes
  delete <site>  remove the site, its router and its hosts

`

// runOnPrem is `cloudburrow onprem`.
func runOnPrem(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		if hasHelpFlag(args) {
			fmt.Fprint(stdout, onPremUsage)
			return nil
		}
		fmt.Fprint(stderr, onPremUsage)
		return errUsage
	}
	verb, rest := args[0], args[1:]
	var name, file string
	switch verb {
	case "list":
	case "get", "delete":
		if len(rest) == 0 || strings.HasPrefix(rest[0], "-") {
			fmt.Fprintf(stderr, "usage: cloudburrow onprem %s <site> [flags]\n", verb)
			return errUsage
		}
		name, rest = rest[0], rest[1:]
	case "apply":
		v, found, r, err := splitFlag(rest, "f", false)
		if err != nil || !found || v == "" {
			fmt.Fprintln(stderr, "usage: cloudburrow onprem apply -f <file> [flags]")
			return errUsage
		}
		file, rest = v, r
	default:
		fmt.Fprint(stderr, onPremUsage)
		return errUsage
	}
	cfg, err := config.Load(config.Options{Args: rest, Output: stderr})
	if err != nil {
		return err
	}
	info, ok := running(cfg)
	if !ok {
		return notRunning(cfg)
	}
	switch verb {
	case "list":
		status, b, err := adminCall(cfg, info, http.MethodGet, "/admin/onprem/sites", nil, nil)
		if err != nil {
			return err
		}
		if status != http.StatusOK {
			return fmt.Errorf("onprem list: %s", adminError(status, b))
		}
		var res struct {
			Sites []OnPremSiteStatus `json:"sites"`
		}
		if err := json.Unmarshal(b, &res); err != nil {
			return err
		}
		tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "NAME\tSTATE\tINTERFACES\tNETWORK\tTUNNELS")
		for _, s := range res.Sites {
			var ts []string
			for _, t := range s.Tunnel {
				x := t.Name + "=" + t.Status
				if t.BGP != "" {
					x += "/BGP " + t.BGP
				}
				ts = append(ts, x)
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", s.Name, s.State, strings.Join(s.Interfaces, ","), s.Network, strings.Join(ts, " "))
		}
		return tw.Flush()
	case "get":
		status, b, err := adminCall(cfg, info, http.MethodGet, "/admin/onprem/sites/"+url.PathEscape(name), nil, nil)
		if err != nil {
			return err
		}
		if status != http.StatusOK {
			return fmt.Errorf("onprem get %s: %s", name, adminError(status, b))
		}
		var out bytes.Buffer
		if json.Indent(&out, b, "", "  ") != nil {
			out.Reset()
			out.Write(b)
		}
		_, err = stdout.Write(out.Bytes())
		return err
	case "delete":
		status, b, err := adminCall(cfg, info, http.MethodDelete, "/admin/onprem/sites/"+url.PathEscape(name), nil, nil)
		if err != nil {
			return err
		}
		if status != http.StatusOK {
			return fmt.Errorf("onprem delete %s: %s", name, adminError(status, b))
		}
		fmt.Fprintf(stdout, "deleted site %s\n", name)
		return nil
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	var sp OnPremSiteSpec
	if err := json.Unmarshal(raw, &sp); err != nil {
		return fmt.Errorf("%s: %w", file, err)
	}
	status, b, err := adminCall(cfg, info, http.MethodPut, "/admin/onprem/sites/"+url.PathEscape(sp.Name), nil, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("onprem apply %s: %s", file, adminError(status, b))
	}
	fmt.Fprintf(stdout, "applied site %s; `cloudburrow onprem get %s` shows its router once it runs\n", sp.Name, sp.Name)
	return nil
}
