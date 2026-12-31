package gib

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/partial"
	"github.com/google/go-containerregistry/pkg/v1/types"
)

const imageName = "io.containerd.image.name"

// Publish the index last. A failed export may leave unreferenced blobs,
// but never replaces the previous index with a partial one.
func (c *Containerizer) writeOCI(ctx context.Context, ref reference, tags []string, images []v1.Image) (*Container, error) {
	dir := c.localPath
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	if err := root.MkdirAll("blobs/sha256", 0o755); err != nil {
		return nil, err
	}
	var desc v1.Descriptor
	for _, img := range images {
		desc, err = storeImage(root, img)
		if err != nil {
			return nil, err
		}
	}
	cfg, err := images[0].ConfigFile()
	if err != nil {
		return nil, err
	}
	var id v1.Hash
	if len(images) > 1 {
		list, err := manifestList(images)
		if err != nil {
			return nil, err
		}
		desc, err = storeManifest(root, list)
		if err != nil {
			return nil, err
		}
		id = desc.Digest
	} else {
		desc.Platform = &v1.Platform{Architecture: cfg.Architecture, OS: cfg.OS}
		id, err = images[0].ConfigName()
		if err != nil {
			return nil, err
		}
	}
	if err := c.updateIndex(ctx, root, desc, ref, tags, cfg.Created.Time); err != nil {
		return nil, err
	}
	return &Container{Digest: desc.Digest, ImageID: id, Tags: tags, TargetImage: ref.String()}, nil
}

// Keep the read-modify-write together. Concurrent builds can populate
// blobs independently, but must never silently lose another writer's tag.
func (c *Containerizer) updateIndex(ctx context.Context, root *os.Root, desc v1.Descriptor, ref reference, tags []string, created time.Time) error {
	const lock = "index.json.lock"
	deadline := time.Now().Add(time.Second)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		f, err := root.OpenFile(lock, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			defer func() { _ = root.Remove(lock) }()
			if err := f.Close(); err != nil {
				return err
			}
			break
		}
		if !errors.Is(err, os.ErrExist) || time.Now().After(deadline) {
			return fmt.Errorf("locking OCI index: %w", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	idx := v1.IndexManifest{SchemaVersion: 2, MediaType: types.OCIImageIndex}
	raw, err := root.ReadFile("index.json")
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &idx); err != nil {
			return fmt.Errorf("index.json: %w", err)
		}
		if idx.SchemaVersion != 2 {
			return fmt.Errorf("unsupported index.json schema version %d", idx.SchemaVersion)
		}
	}
	// BuildKit replaces only the matching name and tag, and uses
	// just the ref annotation for an unnamed export.
	for _, tag := range tags {
		full := ""
		desc.Annotations = map[string]string{refName: tag, "org.opencontainers.image.created": created.UTC().Format(time.RFC3339)}
		if c.localName != "" {
			full = ref.withQualifier(tag).containers()
			desc.Annotations[imageName] = full
		}
		idx.Manifests = slices.DeleteFunc(idx.Manifests, func(d v1.Descriptor) bool {
			return d.Annotations[imageName] == full && d.Annotations[refName] == tag
		})
		idx.Manifests = append(idx.Manifests, desc)
	}
	raw, err = json.Marshal(idx)
	if err != nil {
		return err
	}
	if err := replaceFile(root, "oci-layout", bytes.NewBufferString(`{"imageLayoutVersion":"1.0.0"}`), nil); err != nil {
		return err
	}
	return replaceFile(root, "index.json", bytes.NewReader(raw), nil)
}

func storeImage(root *os.Root, img v1.Image) (v1.Descriptor, error) {
	m, err := img.Manifest()
	if err != nil {
		return v1.Descriptor{}, err
	}
	layers, err := img.Layers()
	if err != nil {
		return v1.Descriptor{}, err
	}
	for i, l := range layers {
		if d := m.Layers[i]; d.MediaType.IsDistributable() {
			if err := storeBlob(root, d, l.Compressed); err != nil {
				return v1.Descriptor{}, err
			}
		}
	}
	if err := storeBlob(root, m.Config, func() (io.ReadCloser, error) {
		raw, err := img.RawConfigFile()
		return io.NopCloser(bytes.NewReader(raw)), err
	}); err != nil {
		return v1.Descriptor{}, err
	}
	return storeManifest(root, img)
}

func storeManifest(root *os.Root, m interface {
	partial.Describable
	RawManifest() ([]byte, error)
}) (v1.Descriptor, error) {
	d, err := partial.Descriptor(m)
	if err != nil {
		return v1.Descriptor{}, err
	}
	err = storeBlob(root, *d, func() (io.ReadCloser, error) {
		raw, err := m.RawManifest()
		return io.NopCloser(bytes.NewReader(raw)), err
	})
	// partial.Descriptor infers an artifact type from the config media
	// type even for an ordinary runnable image.
	d.ArtifactType = ""
	return *d, err
}

func storeBlob(root *os.Root, d v1.Descriptor, open func() (io.ReadCloser, error)) error {
	name := blobPath(d.Digest)
	if f, err := root.Open(name); err == nil {
		valid := checkBlob(f, d.Digest) == nil
		_ = f.Close()
		if valid {
			return nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	r, err := open()
	if err != nil {
		return err
	}
	defer func() { _ = r.Close() }()
	return replaceFile(root, name, r, &d)
}

// A temporary file in the same directory keeps interrupted writes private.
func replaceFile(root *os.Root, name string, r io.Reader, d *v1.Descriptor) error {
	tmp := filepath.Join(filepath.Dir(name), ".gib-"+rand.Text())
	f, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer func() { _ = root.Remove(tmp) }()
	h, n, err := v1.SHA256(io.TeeReader(r, f))
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if d != nil && (n != d.Size || h != d.Digest) {
		return fmt.Errorf("blob does not match descriptor %s", d.Digest)
	}
	return root.Rename(tmp, name)
}

func checkBlob(f *os.File, want v1.Hash) error {
	h, _, err := v1.SHA256(f)
	if err != nil {
		return err
	}
	if h != want {
		return fmt.Errorf("expected blob %s, got %s", want, h)
	}
	return nil
}

// Multiple tags of one image still identify a single base or push input.
func collapseAliases(ds []v1.Descriptor) []v1.Descriptor {
	if len(ds) > 1 && len(tagged(ds)) == len(ds) {
		for _, d := range ds[1:] {
			if d.Digest != ds[0].Digest {
				return ds
			}
		}
		return ds[:1]
	}
	return ds
}

func openOCI(dir string) (*archive, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	marker, err := root.ReadFile("oci-layout")
	if err != nil {
		return nil, err
	}
	var layout struct {
		Version string `json:"imageLayoutVersion"`
	}
	if err = json.Unmarshal(marker, &layout); err != nil {
		return nil, fmt.Errorf("oci-layout: %w", err)
	}
	if layout.Version != "1.0.0" {
		return nil, fmt.Errorf("unsupported OCI layout version %q", layout.Version)
	}
	raw, err := root.ReadFile("index.json")
	if err != nil {
		return nil, err
	}
	return &archive{path: dir, directoryIndex: raw}, nil
}

// Open only referenced blobs, keeping layer data on disk.
func (a *archive) openBlob(h v1.Hash) (*os.File, error) {
	f, err := os.OpenInRoot(a.path, blobPath(h))
	if err != nil {
		return nil, err
	}
	if err = checkBlob(f, h); err == nil {
		_, err = f.Seek(0, io.SeekStart)
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}
