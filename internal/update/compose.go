// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package update

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.yaml.in/yaml/v3"

	"git.rootiest.dev/rootiest/hermes/internal/imageref"
)

// composeNames are the files `docker compose` reads in a directory when nothing names them, in its order.
var composeNames = []string{"compose.yaml", "compose.yml", "docker-compose.yaml", "docker-compose.yml"}

// ImageAt is the compose file that names the image of a compose service, and the image as it is written there (hermes #277: the file an update
// moves to a newer tag). files are the project's compose files as its container's com.docker.compose.project.config_files label lists them (a
// later one overrides an earlier); none, the default file in dir. An image written with a variable (${TAG}) cannot be moved: an error says so.
func ImageAt(dir, service string, files []string) (file, image string, err error) {
	if len(files) == 0 {
		for _, n := range composeNames {
			if _, err := os.Stat(filepath.Join(dir, n)); err == nil {
				files = []string{filepath.Join(dir, n)}
				break
			}
		}
	}
	for _, f := range files {
		if !filepath.IsAbs(f) {
			f = filepath.Join(dir, f)
		}
		b, err := os.ReadFile(f)
		if err != nil {
			return "", "", err
		}
		n, err := imageNode(b, service)
		switch {
		case err != nil:
			return "", "", fmt.Errorf("%s: %w", f, err)
		case n != nil:
			file, image = f, n.Value
		}
	}
	switch {
	case file == "":
		return "", "", fmt.Errorf("no compose file of %s names an image for %s", dir, service)
	case strings.Contains(image, "$"):
		return "", "", fmt.Errorf("%s names %s's image through a variable (%s): move it by hand", file, service, image)
	}
	return file, image, nil
}

// MovedImage is image (as a compose file writes it) on tag, with digest pinned when image pins one: the repository is kept as it is written
// (docker.io/gitea/runner stays so).
func MovedImage(image, tag, digest string) string {
	repo, _, pinned := imageref.Split(image)
	out := repo + ":" + tag
	if pinned != "" && digest != "" {
		out += "@" + digest
	}
	return out
}

// imageNode is the image value of a compose service in a compose file (nil when the service names none there).
func imageNode(b []byte, service string) (*yaml.Node, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(b, &doc); err != nil {
		return nil, err
	}
	if len(doc.Content) == 0 {
		return nil, nil
	}
	services := mapValue(doc.Content[0], "services")
	if services == nil {
		return nil, nil
	}
	svc := mapValue(services, service)
	if svc == nil {
		return nil, nil
	}
	img := mapValue(svc, "image")
	if img != nil && img.Kind != yaml.ScalarNode {
		return nil, errors.New(service + "'s image is not a plain value")
	}
	return img, nil
}

func mapValue(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

// SetImage is the compose file b with service's image changed from from to to, everything else kept byte for byte (its comments, its layout).
// When the image is to already, b is returned as it is: a step run twice changes nothing. Any other image is an error: someone changed the file.
func SetImage(b []byte, service, from, to string) ([]byte, error) {
	n, err := imageNode(b, service)
	switch {
	case err != nil:
		return nil, err
	case n == nil:
		return nil, fmt.Errorf("it names no image for %s", service)
	case n.Value == to:
		return b, nil
	case n.Value != from:
		return nil, fmt.Errorf("%s's image is %s, not %s as planned: it was changed since", service, n.Value, from)
	}
	lines := strings.SplitAfter(string(b), "\n")
	if n.Line < 1 || n.Line > len(lines) {
		return nil, errors.New("the image's line is not in the file")
	}
	line := lines[n.Line-1]
	col := n.Column - 1
	if col < 0 || col >= len(line) {
		return nil, errors.New("the image's column is not on its line")
	}
	rest := line[col:]
	var old string
	switch n.Style {
	case yaml.DoubleQuotedStyle, yaml.SingleQuotedStyle:
		q := rest[:1]
		end := strings.Index(rest[1:], q)
		if end < 0 {
			return nil, errors.New("the image's quotes do not close on its line")
		}
		old = rest[:end+2]
		to = q + to + q
	case 0:
		old = from
	default:
		return nil, errors.New("the image is written in a style that is not moved by Hermes: move it by hand")
	}
	if !strings.HasPrefix(rest, old) {
		return nil, errors.New("the image is not written on one line as it reads")
	}
	lines[n.Line-1] = line[:col] + to + rest[len(old):]
	out := []byte(strings.Join(lines, ""))
	if n2, err := imageNode(out, service); err != nil || n2 == nil || strings.Trim(to, `"'`) != n2.Value {
		return nil, errors.New("the changed file does not read back with the new image")
	}
	return out, nil
}

// MoveCompose moves service's image in file from from to to, after keeping the file as it was in backup (once: a step run twice keeps the first
// copy, the file from before the update). The file is replaced whole (a temporary file renamed over it), with its mode.
func MoveCompose(file, backup, service, from, to string) error {
	b, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	if _, err := os.Stat(backup); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(filepath.Dir(backup), 0o700); err != nil {
			return err
		}
		if err := writeFile(backup, b, 0o600); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	out, err := SetImage(b, service, from, to)
	if err != nil {
		return fmt.Errorf("%s: %w", file, err)
	}
	st, err := os.Stat(file)
	if err != nil {
		return err
	}
	return writeFile(file, out, st.Mode().Perm())
}

// RestoreCompose puts the compose file back as it was before the update (the rollback). Without a backup the move never happened.
func RestoreCompose(file, backup string) error {
	b, err := os.ReadFile(backup)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	mode := os.FileMode(0o644)
	if st, err := os.Stat(file); err == nil {
		mode = st.Mode().Perm()
	}
	return writeFile(file, b, mode)
}

func writeFile(path string, b []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".hermes-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// FollowMove is a backup's side of a compose tag the home of its group moved (hermes #277): the backup's own compose file for the compose service,
// in dir, is moved the same way, after a copy of it is kept in backup. from and to are the image as the home's file wrote it before and after.
// The backup's file must name the same image as the home's did (the same repository, tag and digest pin, however the repository is spelled): it
// then moves to to's tag and digest, its repository kept as written. A file that names to's image already has nothing to move (a follow asked
// twice). Any other image is refused: the backup's compose file differs from the home's, and only a person can say which is right. With check
// set, nothing is written: the error says whether the move could be made.
func FollowMove(dir, compose, from, to, backup string, check bool) (file string, moved bool, err error) {
	file, image, err := ImageAt(dir, compose, nil)
	if err != nil {
		return "", false, err
	}
	_, toTag, toDigest := imageref.Split(to)
	switch {
	case sameImage(image, to):
		return file, false, nil
	case !sameImage(image, from):
		return file, false, fmt.Errorf("%s names %s for %s, not %s as the home's compose file did before the move: move it by hand", file, image, compose, from)
	case toTag == "":
		return file, false, fmt.Errorf("the home's new image %s names no tag", to)
	}
	target := MovedImage(image, toTag, toDigest)
	if check {
		b, err := os.ReadFile(file)
		if err == nil {
			_, err = SetImage(b, compose, image, target)
		}
		if err != nil {
			return file, false, fmt.Errorf("%s: %w", file, err)
		}
		return file, false, nil
	}
	if err := MoveCompose(file, backup, compose, image, target); err != nil {
		return file, false, err
	}
	return file, true, nil
}

// sameImage says whether two images as compose files write them name the same one: repository (docker.io/ and library/ aside), tag (latest when
// none) and digest pin.
func sameImage(a, b string) bool {
	ra, ta, da := imageref.Split(a)
	rb, tb, db := imageref.Split(b)
	if ta == "" {
		ta = "latest"
	}
	if tb == "" {
		tb = "latest"
	}
	return imageref.Name(ra) == imageref.Name(rb) && ta == tb && da == db
}
