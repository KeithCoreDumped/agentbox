package container

import (
	"fmt"
	"io"
	"path"
	"slices"
	"sort"
	"strings"

	"github.com/KeithCoreDumped/agentbox/internal/homes"
)

// Image repositories Agentbox creates or pulls (plan
// 261102-cli-workspace-unit §3.7); matched on the last path element so
// registry prefixes do not matter.
var agentboxRepos = map[string]bool{"agentbox-base": true, "agentbox-env": true, SnapshotTagRepo: true}

// AgentboxImage is one physical image: every agentbox tag that points at
// it, or none for an untagged snapshot commit.
type AgentboxImage struct {
	ID   string
	Refs []string
}

// Display lists the tags and the 12-char image ID, or only the ID when
// the image is untagged.
func (img AgentboxImage) Display() string {
	if len(img.Refs) == 0 {
		return ShortImageID(img.ID)
	}
	return strings.Join(img.Refs, ", ") + " (" + ShortImageID(img.ID) + ")"
}

// AgentboxImages lists agentbox-base/env/snapshot images and untagged
// snapshot commits, one entry per image ID with all of its tags.
func AgentboxImages() ([]AgentboxImage, error) {
	out, err := runDocker("image", "ls", "--format", "{{.Repository}}\t{{.Tag}}\t{{.ID}}")
	if err != nil {
		return nil, err
	}
	// byID is keyed by short ID, so a tagged snapshot is listed once, by
	// its tags, and not again by the full ID the label query returns.
	byID := map[string]*AgentboxImage{}
	var imgs []*AgentboxImage
	add := func(id string) *AgentboxImage {
		key := ShortImageID(id)
		if img := byID[key]; img != nil {
			return img
		}
		img := &AgentboxImage{ID: id}
		byID[key] = img
		imgs = append(imgs, img)
		return img
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		f := strings.Split(line, "\t")
		if len(f) != 3 || !agentboxRepos[path.Base(f[0])] {
			continue
		}
		img := add(f[2])
		if ref := f[0] + ":" + f[1]; f[1] != "<none>" && !slices.Contains(img.Refs, ref) {
			img.Refs = append(img.Refs, ref)
		}
	}
	snaps, err := runDocker("image", "ls", "--all", "-q", "--no-trunc", "--filter", "label="+labelSnapshotMark+"=true")
	if err != nil {
		return nil, err
	}
	for _, id := range strings.Fields(string(snaps)) {
		add(id)
	}
	list := make([]AgentboxImage, len(imgs))
	for i, img := range imgs {
		sort.Strings(img.Refs)
		list[i] = *img
	}
	sort.Slice(list, func(i, j int) bool { return list[i].sortKey() < list[j].sortKey() })
	return list, nil
}

func (img AgentboxImage) sortKey() string {
	if len(img.Refs) > 0 {
		return img.Refs[0]
	}
	return img.ID
}

// RemoveImages removes every tag of each image (the last one deletes
// it), or the ID of an untagged image, retrying while children block
// parents. Images still in use are reported, not forced. A ref already
// gone (for example a snapshot removed with its workspace) is not
// reported again.
func RemoveImages(imgs []AgentboxImage, progress io.Writer) []error {
	type pending struct {
		img     AgentboxImage
		refs    []string
		removed bool
	}
	var left []*pending
	for _, img := range imgs {
		refs := img.Refs
		if len(refs) == 0 {
			refs = []string{img.ID}
		}
		left = append(left, &pending{img: img, refs: refs})
	}
	var errs []error
	for len(left) > 0 {
		var next []*pending
		errs = nil
		progressed := false
		for _, p := range left {
			var keep []string
			for _, ref := range p.refs {
				_, err := runDocker("image", "rm", ref)
				if err != nil && noSuchImage(err) {
					progressed = true
					continue
				}
				if err != nil {
					keep = append(keep, ref)
					errs = append(errs, fmt.Errorf("%s: %w", displayRef(ref), err))
					continue
				}
				progressed, p.removed = true, true
			}
			if p.refs = keep; len(keep) > 0 {
				next = append(next, p)
			} else if p.removed {
				fmt.Fprintf(progress, "agentbox: removed image %s\n", p.img.Display())
			}
		}
		if !progressed {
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
