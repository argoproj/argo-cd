// Compare one ApplicationSet Git file generator's inputs in a local checkout.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	log "github.com/sirupsen/logrus"

	"github.com/argoproj/argo-cd/v3/util/git"
)

type rule struct {
	Path    string `json:"path"`
	Exclude bool   `json:"exclude"`
}

func main() {
	log.SetLevel(log.WarnLevel)
	os.Exit(run(context.Background(), os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(ctx context.Context, args []string, input io.Reader, stdout, stderr io.Writer) int {
	if len(args) != 1 {
		fmt.Fprintln(stderr, "usage: check-git-file-globbing REPO_ROOT < files.json")
		return 2
	}
	changed, err := check(ctx, args[0], input, stdout)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	if changed {
		return 1
	}
	return 0
}

func check(ctx context.Context, root string, input io.Reader, out io.Writer) (bool, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return false, err
	}
	if _, err := os.Stat(filepath.Join(root, ".git")); err != nil {
		return false, fmt.Errorf("expected the root of a Git checkout: %w", err)
	}
	var rules []rule
	dec := json.NewDecoder(input)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rules); err != nil {
		return false, fmt.Errorf("decode git.files: %w", err)
	}
	if len(rules) == 0 || dec.Decode(new(any)) != io.EOF {
		return false, errors.New("supply one non-empty git.files array")
	}
	client, err := git.NewClientExt("", root, git.NopCreds{}, false, false, "", "")
	if err != nil {
		return false, err
	}
	old, err := matches(ctx, client, rules, false)
	if err != nil {
		return false, fmt.Errorf("legacy matching: %w", err)
	}
	next, err := matches(ctx, client, rules, true)
	if err != nil {
		return false, fmt.Errorf("doublestar matching: %w", err)
	}
	var changes []string
	for name := range old {
		if !next[name] {
			changes = append(changes, fmt.Sprintf("removed %q", name))
		}
	}
	for name := range next {
		if !old[name] {
			changes = append(changes, fmt.Sprintf("added %q", name))
		}
	}
	slices.Sort(changes)
	for _, line := range changes {
		if _, err := fmt.Fprintln(out, line); err != nil {
			return false, err
		}
	}
	return len(changes) != 0, nil
}

func matches(ctx context.Context, client git.Client, rules []rule, doublestar bool) (map[string]bool, error) {
	files := make(map[string]bool)
	// As in generateRepoSourceFileParams, exclusions win regardless of order.
	for _, exclude := range []bool{false, true} {
		for _, r := range rules {
			if r.Exclude != exclude {
				continue
			}
			if !filepath.IsLocal(r.Path) || strings.Contains(r.Path, "{{") {
				return nil, fmt.Errorf("expected a resolved relative pattern, got %q", r.Path)
			}
			names, err := client.LsFiles(ctx, r.Path, doublestar)
			if err != nil {
				return nil, fmt.Errorf("pattern %q: %w", r.Path, err)
			}
			for _, name := range names {
				info, err := os.Stat(filepath.Join(client.Root(), name))
				if err != nil {
					return nil, err
				}
				if !info.Mode().IsRegular() {
					return nil, fmt.Errorf("pattern %q matched a non-regular file %q", r.Path, name)
				}
				if exclude {
					delete(files, name)
				} else {
					files[name] = true
				}
			}
		}
	}
	return files, nil
}
