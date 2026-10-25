// Command gentools pins the daily tools in environment/tools.json: it
// downloads each official artifact for the given versions and records its
// URL and SHA256. With -verify it re-downloads the pinned artifacts and
// checks their SHA256 (CI). Hosts never query versions; they use this table.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"

	"github.com/KeithCoreDumped/agentbox/internal/release"
)

var platforms = []string{"linux/amd64", "linux/arm64"}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "gentools: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	fs := flag.NewFlagSet("gentools", flag.ContinueOnError)
	uv := fs.String("uv", "", "uv version to pin (default: keep current)")
	gh := fs.String("gh", "", "gh version to pin (default: keep current)")
	path := fs.String("file", "environment/tools.json", "pinned tool table")
	verify := fs.Bool("verify", false, "download pinned artifacts and verify SHA256 only")
	if err := fs.Parse(args); err != nil {
		return err
	}
	raw, err := os.ReadFile(*path)
	if err != nil {
		return err
	}
	var tools map[string]release.Tool
	if err = json.Unmarshal(raw, &tools); err != nil {
		return err
	}
	if *verify {
		return verifyAll(tools)
	}
	for name, v := range map[string]string{"uv": *uv, "gh": *gh} {
		if v == "" {
			v = tools[name].Version
		}
		t := release.Tool{Version: v, Artifacts: map[string]release.ToolArtifact{}}
		for _, p := range platforms {
			url, err := release.PinnedToolURL(name, v, p)
			if err != nil {
				return err
			}
			sum, err := download(url)
			if err != nil {
				return err
			}
			t.Artifacts[p] = release.ToolArtifact{URL: url, SHA256: sum}
			fmt.Fprintf(os.Stderr, "%s %s %s %s\n", name, v, p, sum)
		}
		tools[name] = t
	}
	if err = release.ValidateTools(tools); err != nil {
		return err
	}
	out, err := json.MarshalIndent(tools, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(*path, append(out, '\n'), 0o644)
}

func verifyAll(tools map[string]release.Tool) error {
	if err := release.ValidateTools(tools); err != nil {
		return err
	}
	names := make([]string, 0, len(tools))
	for name := range tools {
		names = append(names, name)
	}
	sort.Strings(names)
	var errs []error
	for _, name := range names {
		for _, p := range platforms {
			a := tools[name].Artifacts[p]
			sum, err := download(a.URL)
			if err == nil && sum != a.SHA256 {
				err = fmt.Errorf("SHA256 mismatch: got %s, pinned %s", sum, a.SHA256)
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("%s %s: %w", name, p, err))
				continue
			}
			fmt.Printf("%s %s %s ok\n", name, tools[name].Version, p)
		}
	}
	return errors.Join(errs...)
}

func download(url string) (string, error) {
	resp, err := http.Get(url)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%s: HTTP %d", url, resp.StatusCode)
	}
	h := sha256.New()
	if _, err = io.Copy(h, io.LimitReader(resp.Body, 512<<20)); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
