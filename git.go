package main

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path"
	"strings"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/config"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/filemode"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/storage/memory"
	"github.com/moby/patternmatcher"
	"github.com/moby/patternmatcher/ignorefile"
)

func (a *App) resolveCommit(ctx context.Context) (string, error) {
	if a.Git.Commit != "" {
		return normalizeCommit("commit", a.Git.Commit)
	}
	remote := git.NewRemote(memory.NewStorage(), &config.RemoteConfig{
		Name: "origin", URLs: []string{a.Git.Remote},
	})
	list, err := remote.ListContext(ctx, &git.ListOptions{})
	if err != nil {
		return "", err
	}
	refs := map[plumbing.ReferenceName]*plumbing.Reference{}
	for _, r := range list {
		refs[r.Name()] = r
	}
	name := plumbing.HEAD
	if a.Git.Branch != "" {
		name = plumbing.NewBranchReferenceName(a.Git.Branch)
	}
	ref := refs[name]
	if ref != nil && ref.Type() == plumbing.SymbolicReference {
		ref = refs[ref.Target()]
	}
	if ref == nil {
		return "", fmt.Errorf("ref %s not found", name)
	}
	return ref.Hash().String(), nil
}

func (d *Daemon) poll(ctx context.Context, a *App, ready chan<- string) {
	last := ""
	for {
		commit, err := a.resolveCommit(ctx)
		if err != nil {
			slog.Warn("git check failed", "app", a.Name, "err", err)
		} else if commit != last {
			last = commit
			select {
			case ready <- commit:
			case <-ctx.Done():
				return
			}
		}
		if sleep(ctx, time.Minute) != nil {
			return
		}
	}
}

func (d *Daemon) ensureImage(ctx context.Context, a *App, commit string) error {
	_, err := d.moby.ImageInspect(ctx, a.Tag(commit))
	if cerrdefs.IsNotFound(err) {
		return d.build(ctx, a, commit)
	}
	return err
}

func collectGitIgnorePatterns(tree *object.Tree, ignorefiles ...string) ([]string, error) {
	var excludes []string
	for _, name := range ignorefiles {
		f, err := tree.File(name)
		switch {
		case err == nil:
			body, err := f.Contents()
			if err != nil {
				return nil, fmt.Errorf("read %s: %w", name, err)
			}
			patterns, err := ignorefile.ReadAll(strings.NewReader(body))
			if err != nil {
				return nil, fmt.Errorf("read %s: %w", name, err)
			}
			excludes = append(excludes, patterns...)
		case errors.Is(err, object.ErrFileNotFound):
		default:
			return nil, fmt.Errorf("read %s: %w", name, err)
		}
	}
	return excludes, nil
}

func gitContext(ctx context.Context, a *App, commit string) (io.ReadCloser, error) {
	opts := &git.CloneOptions{URL: a.Git.Remote, NoCheckout: true}
	if a.Git.Commit == "" {
		opts.Depth, opts.SingleBranch = 1, true
		if a.Git.Branch != "" {
			opts.ReferenceName = plumbing.NewBranchReferenceName(a.Git.Branch)
		}
	}
	r, err := git.CloneContext(ctx, memory.NewStorage(), nil, opts)
	if err != nil {
		return nil, err
	}
	if _, err := r.CommitObject(plumbing.NewHash(commit)); err != nil {
		// a shallow clone only has the tip but a rollback target may be an older commit
		r, err = git.CloneContext(ctx, memory.NewStorage(), nil, &git.CloneOptions{
			URL: a.Git.Remote, NoCheckout: true,
		})
		if err != nil {
			return nil, err
		}
	}
	c, err := r.CommitObject(plumbing.NewHash(commit))
	if err != nil {
		return nil, err
	}
	tree, err := c.Tree()
	if err != nil {
		return nil, err
	}
	if dir := path.Clean(a.Git.Dir); dir != "." {
		if tree, err = tree.Tree(dir); err != nil {
			return nil, err
		}
	}

	excludes, err := collectGitIgnorePatterns(tree,
		".dockerignore", ".miniinfraignore", ".infraignore", ".vercelignore")
	if err != nil {
		return nil, fmt.Errorf("collect ignore patterns: %w", err)
	}
	pm, err := patternmatcher.New(excludes)
	if err != nil {
		return nil, fmt.Errorf("ignore patterns: %w", err)
	}

	pr, pw := io.Pipe()
	go func() {
		tw := tar.NewWriter(pw)
		err := tree.Files().ForEach(func(f *object.File) error {
			skip, err := pm.MatchesOrParentMatches(f.Name)
			if err != nil {
				return err
			}
			if skip {
				return nil
			}
			h := &tar.Header{Name: f.Name, Mode: 0o644, Size: f.Size, Typeflag: tar.TypeReg}
			switch f.Mode {
			case filemode.Executable:
				h.Mode = 0o755
			case filemode.Symlink:
				target, err := f.Contents()
				if err != nil {
					return err
				}
				h.Typeflag, h.Linkname, h.Size = tar.TypeSymlink, target, 0
				return tw.WriteHeader(h)
			}
			if err := tw.WriteHeader(h); err != nil {
				return err
			}
			rd, err := f.Reader()
			if err != nil {
				return err
			}
			defer rd.Close()
			_, err = io.Copy(tw, rd)
			return err
		})
		if err == nil {
			err = tw.Close()
		}
		pw.CloseWithError(err)
	}()
	return pr, nil
}
