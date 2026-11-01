package replay

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os/exec"
	"strings"
)

// Docker is the subset of container operations replay needs. Every command
// runs as root. Tests substitute a fake.
type Docker interface {
	// Exec runs argv in a running container (docker exec -u 0).
	Exec(ctx context.Context, container string, argv []string, stdin io.Reader, stdout, stderr io.Writer) error
	// RunImage runs argv in a throwaway, network-less container of image
	// (docker run --rm -u 0 --network none).
	RunImage(ctx context.Context, image string, argv []string, stdin io.Reader, stdout, stderr io.Writer) error
	// ImageID returns the local image ID of ref, or "" when it is absent.
	ImageID(ctx context.Context, ref string) (string, error)
	// Pull pulls ref.
	Pull(ctx context.Context, ref string) error
}

// CLI implements Docker with the docker command line.
type CLI struct {
	// Bin is the docker binary; empty means "docker".
	Bin string
}

func (c CLI) bin() string {
	if c.Bin == "" {
		return "docker"
	}
	return c.Bin
}

func (c CLI) run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	cmd := exec.CommandContext(ctx, c.bin(), args...)
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	var errBuf bytes.Buffer
	if stderr == nil {
		cmd.Stderr = &errBuf
	} else {
		cmd.Stderr = io.MultiWriter(stderr, &errBuf)
	}
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errBuf.String())
		if msg != "" {
			return fmt.Errorf("docker %s: %w: %s", args[0], err, lastLines(msg, 5))
		}
		return fmt.Errorf("docker %s: %w", args[0], err)
	}
	return nil
}

func (c CLI) Exec(ctx context.Context, container string, argv []string, stdin io.Reader, stdout, stderr io.Writer) error {
	args := []string{"exec", "-u", "0"}
	if stdin != nil {
		args = append(args, "-i")
	}
	args = append(append(args, container), argv...)
	return c.run(ctx, args, stdin, stdout, stderr)
}

func (c CLI) RunImage(ctx context.Context, image string, argv []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(argv) == 0 {
		return fmt.Errorf("no command")
	}
	args := []string{"run", "--rm", "-u", "0", "--network", "none", "--label", "io.agentbox.replay-probe=true"}
	if stdin != nil {
		args = append(args, "-i")
	}
	args = append(args, "--entrypoint", argv[0], image)
	args = append(args, argv[1:]...)
	return c.run(ctx, args, stdin, stdout, stderr)
}

func (c CLI) ImageID(ctx context.Context, ref string) (string, error) {
	var out bytes.Buffer
	cmd := exec.CommandContext(ctx, c.bin(), "image", "inspect", "--format", "{{.Id}}", ref)
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		if _, ok := err.(*exec.ExitError); ok {
			return "", nil
		}
		return "", err
	}
	return strings.TrimSpace(out.String()), nil
}

func (c CLI) Pull(ctx context.Context, ref string) error {
	return c.run(ctx, []string{"pull", "--quiet", ref}, nil, io.Discard, nil)
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "; ")
}

// execOut runs argv and returns stdout; the error carries stderr's tail.
func execOut(ctx context.Context, d Docker, container string, argv []string, stdin io.Reader) (string, error) {
	var out, errBuf bytes.Buffer
	err := d.Exec(ctx, container, argv, stdin, &out, &errBuf)
	if err != nil {
		if msg := strings.TrimSpace(errBuf.String()); msg != "" && !strings.Contains(err.Error(), msg) {
			err = fmt.Errorf("%w: %s", err, lastLines(msg, 5))
		}
	}
	return out.String(), err
}

// collect runs the collector in a container.
func collect(ctx context.Context, d Docker, container string) (*Snapshot, error) {
	out, err := execOut(ctx, d, container, []string{"sh", "-s"}, strings.NewReader(CollectorScript))
	if err != nil {
		return nil, fmt.Errorf("collect system state in %s: %w", container, err)
	}
	return ParseSnapshot([]byte(out))
}
