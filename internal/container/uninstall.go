package container

import (
	"fmt"
	"io"
	"path"
	"sort"
	"strings"

	"github.com/KeithCoreDumped/agentbox/internal/homes"
)

// Image repositories Agentbox creates or pulls (plan
// 261102-cli-workspace-unit §3.7); matched on the last path element so
// registry prefixes do not matter.
var agentboxRepos = map[string]bool{"agentbox-base": true, "agentbox-env": true, SnapshotTagRepo: true}

// AgentboxImages lists tagged agentbox-base/env/snapshot images and
// untagged snapshot commits, as references `docker image rm` accepts.
func AgentboxImages() ([]string, error) {
	out, err := runDocker("image", "ls", "--format", "{{.Repository}}\t{{.Tag}}\t{{.ID}}")
	if err != nil {
		return nil, err
	}
	// seen holds refs and the short IDs of listed images, so a tagged
	// snapshot is listed once, by its tag, and not again by its ID.
	seen := map[string]bool{}
	var refs []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		f := strings.Split(line, "\t")
		if len(f) != 3 || !agentboxRepos[path.Base(f[0])] {
			continue
		}
		ref := f[0] + ":" + f[1]
		if f[1] == "<none>" {
			ref = f[2]
		}
		if !seen[ref] {
			seen[ref] = true
			refs = append(refs, ref)
		}
		seen[ShortImageID(f[2])] = true
	}
	snaps, err := runDocker("image", "ls", "--all", "-q", "--no-trunc", "--filter", "label="+labelSnapshotMark+"=true")
	if err != nil {
		return nil, err
	}
	for _, id := range strings.Fields(string(snaps)) {
		if !seen[id] && !seen[ShortImageID(id)] {
			seen[id] = true
			refs = append(refs, id)
		}
	}
	sort.Strings(refs)
	return refs, nil
}

// RemoveImages removes refs, retrying while children block parents.
// Images still in use are reported, not forced. An image already gone
// (for example a snapshot removed with its workspace) is not reported
// again.
func RemoveImages(refs []string, progress io.Writer) []error {
	left := refs
	var errs []error
	for len(left) > 0 {
		var next []string
		errs = nil
		for _, ref := range left {
			_, err := runDocker("image", "rm", ref)
			if err != nil && noSuchImage(err) {
				continue
			}
			if err != nil {
				next = append(next, ref)
				errs = append(errs, fmt.Errorf("%s: %w", displayRef(ref), err))
				continue
			}
			fmt.Fprintf(progress, "agentbox: removed image %s\n", displayRef(ref))
		}
		if len(next) == len(left) {
			return errs
		}
		left = next
	}
	return nil
}

func displayRef(ref string) string {
	if strings.Contains(ref, ":") && !strings.HasPrefix(ref, "sha256:") {
		return ref
	}
	return ShortImageID(ref)
}

// ProxyResources lists proxy sidecar containers and networks by their
// agentbox.role label.
func ProxyResources() (containers, networks []string, err error) {
	containers, err = psIDs("label=agentbox.role")
	if err != nil {
		return nil, nil, err
	}
	out, err := runDocker("network", "ls", "-q", "--filter", "label=agentbox.role")
	if err != nil {
		return nil, nil, err
	}
	return containers, strings.Fields(string(out)), nil
}

// RemoveProxyResources stops the keeper and removes the sidecar
// containers and networks.
func RemoveProxyResources(progress io.Writer) error {
	containers, networks, err := ProxyResources()
	if err != nil {
		return err
	}
	if len(containers) == 0 && len(networks) == 0 {
		return nil
	}
	_ = stopProxyKeeper()
	for _, c := range containers {
		if _, err := runDocker("rm", "-f", c); err != nil && !noSuchContainer(err) {
			return fmt.Errorf("remove proxy container %s: %w", ShortImageID(c), err)
		}
	}
	for _, n := range networks {
		if _, err := runDocker("network", "rm", n); err != nil {
			return fmt.Errorf("remove proxy network %s: %w", ShortImageID(n), err)
		}
	}
	fmt.Fprintf(progress, "agentbox: removed proxy sidecar (%d containers, %d networks)\n", len(containers), len(networks))
	return nil
}

// HomeVolumes reports the HOME volume and old shared profile volumes
// that exist.
func HomeVolumes() (current bool, legacy []string, err error) {
	out, err := runDocker("volume", "ls", "-q", "--filter", "name=agentbox-home")
	if err != nil {
		return false, nil, err
	}
	for _, v := range strings.Fields(string(out)) {
		switch {
		case v == homesVolumeName():
			current = true
		case strings.HasPrefix(v, "agentbox-home-"):
			legacy = append(legacy, v)
		}
	}
	sort.Strings(legacy)
	return current, legacy, nil
}

// RemoveVolume deletes a named volume.
func RemoveVolume(name string) error {
	_, err := runDocker("volume", "rm", name)
	return err
}

func homesVolumeName() string { return homes.VolumeName }
