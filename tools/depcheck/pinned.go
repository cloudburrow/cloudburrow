package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
)

// classifyPinnedFiles checks a component whose Dockerfiles fetch package
// files by URL (pinnedFiles): withdrawn when any file's URL no longer
// answers, candidate when an index lists other versions than the pin,
// current when every file is served and every index lists its pin.
func classifyPinnedFiles(client *http.Client, c component) result {
	keys := make([]string, 0, len(c.PinnedFiles))
	for k := range c.PinnedFiles {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var withdrawn, unreachable, newer []string
	latest := map[string]bool{}
	for _, k := range keys {
		f := c.PinnedFiles[k]
		served, err := fileServed(client, f.URL)
		switch {
		case err != nil:
			unreachable = append(unreachable, fmt.Sprintf("%s: %s: %v", k, f.URL, err))
			continue
		case !served:
			withdrawn = append(withdrawn, fmt.Sprintf("%s: %s %s is no longer served (%s)", k, f.Package, f.Version, f.URL))
		}
		listed, err := indexVersions(client, f.Index, f.Package)
		if err != nil {
			unreachable = append(unreachable, fmt.Sprintf("%s: %s: %v", k, f.Index, err))
			continue
		}
		listed = uniq(listed)
		if len(listed) == 0 {
			withdrawn = append(withdrawn, fmt.Sprintf("%s: %s lists no %s", k, f.Index, f.Package))
			continue
		}
		pinListed := false
		for _, v := range listed {
			pinListed = pinListed || v == f.Version
		}
		if !pinListed {
			newer = append(newer, fmt.Sprintf("%s: %s lists %s, not the pin %s", k, f.Index, strings.Join(listed, ", "), f.Version))
			for _, v := range listed {
				latest[v] = true
			}
		}
	}
	switch {
	case len(withdrawn) > 0:
		return result{Status: statusWithdrawn, Detail: strings.Join(append(withdrawn, newer...), "; ")}
	case len(unreachable) > 0:
		return result{Status: statusUnreachable, Detail: strings.Join(unreachable, "; ")}
	case len(newer) > 0:
		vs := make([]string, 0, len(latest))
		for v := range latest {
			vs = append(vs, v)
		}
		sort.Strings(vs)
		return result{Status: statusCandidate, Latest: strings.Join(vs, ", ") + " (" + strings.Join(newer, "; ") + ")"}
	}
	return result{Status: statusCurrent, Latest: c.Version + " (every pinned file served and listed)"}
}

// fileServed asks for the first byte of u: true when the server answers
// 200 or 206, false when it answers 404 or 410.
func fileServed(client *http.Client, u string) (bool, error) {
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Range", "bytes=0-0")
	resp, err := client.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<10))
	switch resp.StatusCode {
	case http.StatusOK, http.StatusPartialContent:
		return true, nil
	case http.StatusNotFound, http.StatusGone:
		return false, nil
	}
	return false, fmt.Errorf("HTTP %d", resp.StatusCode)
}

// get fetches u whole, up to 64 MiB.
func get(client *http.Client, u string) ([]byte, error) {
	resp, err := client.Get(u)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 64<<20))
}

// indexVersions returns the versions of pkg an index lists: an apt
// Packages file's stanzas, or a yum repomd.xml's primary metadata, as
// epoch:version-release (the epoch left out when it is 0).
func indexVersions(client *http.Client, index, pkg string) ([]string, error) {
	body, err := get(client, index)
	if err != nil {
		return nil, err
	}
	if !strings.HasSuffix(index, "repomd.xml") {
		return aptVersions(body, pkg), nil
	}
	var md struct {
		Data []struct {
			Type     string `xml:"type,attr"`
			Location struct {
				Href string `xml:"href,attr"`
			} `xml:"location"`
		} `xml:"data"`
	}
	if err := xml.Unmarshal(body, &md); err != nil {
		return nil, fmt.Errorf("repomd.xml: %v", err)
	}
	for _, d := range md.Data {
		if d.Type != "primary" {
			continue
		}
		base, err := url.Parse(strings.TrimSuffix(index, "repodata/repomd.xml"))
		if err != nil {
			return nil, err
		}
		ref, err := url.Parse(d.Location.Href)
		if err != nil {
			return nil, err
		}
		primary := base.ResolveReference(ref).String()
		b, err := get(client, primary)
		if err != nil {
			return nil, fmt.Errorf("%s: %v", primary, err)
		}
		if strings.HasSuffix(primary, ".gz") {
			zr, err := gzip.NewReader(bytes.NewReader(b))
			if err != nil {
				return nil, fmt.Errorf("%s: %v", primary, err)
			}
			if b, err = io.ReadAll(io.LimitReader(zr, 256<<20)); err != nil {
				return nil, fmt.Errorf("%s: %v", primary, err)
			}
		}
		return yumVersions(b, pkg)
	}
	return nil, fmt.Errorf("repomd.xml names no primary metadata")
}

// aptVersions returns the Version of every stanza of a Packages file whose
// Package is pkg, in the file's order.
func aptVersions(body []byte, pkg string) []string {
	var out []string
	var name, version string
	flush := func() {
		if name == pkg && version != "" {
			out = append(out, version)
		}
		name, version = "", ""
	}
	sc := bufio.NewScanner(bytes.NewReader(body))
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.TrimSpace(line) == "":
			flush()
		case strings.HasPrefix(line, "Package: "):
			name = strings.TrimSpace(strings.TrimPrefix(line, "Package: "))
		case strings.HasPrefix(line, "Version: "):
			version = strings.TrimSpace(strings.TrimPrefix(line, "Version: "))
		}
	}
	flush()
	return out
}

// yumVersions returns the epoch:version-release of every package named pkg
// in a primary.xml.
func yumVersions(body []byte, pkg string) ([]string, error) {
	var primary struct {
		Packages []struct {
			Name    string `xml:"name"`
			Version struct {
				Epoch string `xml:"epoch,attr"`
				Ver   string `xml:"ver,attr"`
				Rel   string `xml:"rel,attr"`
			} `xml:"version"`
		} `xml:"package"`
	}
	if err := xml.Unmarshal(body, &primary); err != nil {
		return nil, fmt.Errorf("primary.xml: %v", err)
	}
	var out []string
	for _, p := range primary.Packages {
		if p.Name != pkg {
			continue
		}
		v := p.Version.Ver + "-" + p.Version.Rel
		if p.Version.Epoch != "" && p.Version.Epoch != "0" {
			v = p.Version.Epoch + ":" + v
		}
		out = append(out, v)
	}
	return out, nil
}

// uniq returns vs without repeats, in first-seen order: a yum primary.xml
// can list one version once for each architecture.
func uniq(vs []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, v := range vs {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}
