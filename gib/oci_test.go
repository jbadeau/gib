package gib

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/go-containerregistry/pkg/compression"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	staticlayer "github.com/google/go-containerregistry/pkg/v1/static"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/stretchr/testify/require"
)

func layoutFile(t *testing.T, dir, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, name))
	require.NoError(t, err)
	return b
}

func TestOCIDirectoryMatchesTarAndRepairsBlobs(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "out", "app")
	src := filepath.Join(t.TempDir(), "hello.txt")
	require.NoError(t, os.WriteFile(src, []byte("hello"), 0o644))
	l, err := NewFileEntriesLayerBuilder().SetName("app").AddEntry(src, "/app/hello.txt").Build()
	require.NoError(t, err)
	builder := FromScratch().AddFileEntriesLayer(l)
	target := ToOCI(dir, WithImageName("acme/app:1"))
	result, err := builder.Containerize(t.Context(), target)
	require.NoError(t, err)
	_, tar := entries(t, built(t, OCIFormat))
	var idx v1.IndexManifest
	require.NoError(t, json.Unmarshal(tar["index.json"], &idx))
	require.Equal(t, idx.Manifests[0].Digest, result.Digest)
	require.False(t, result.ImagePushed)
	original := layoutFile(t, dir, "index.json")
	for name, b := range tar {
		if name == "index.json" || name == "oci-layout" {
			continue
		}
		require.Equal(t, b, layoutFile(t, dir, name))
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), bytes.Repeat([]byte{'x'}, len(b)), 0o644))
	}
	_, err = FromImage(OCISource(dir)).Containerize(t.Context(), ToOCI(t.TempDir()))
	require.ErrorContains(t, err, "expected blob")
	again, err := builder.Containerize(t.Context(), target)
	require.NoError(t, err)
	require.Equal(t, result, again)
	require.Equal(t, original, layoutFile(t, dir, "index.json"))
	for name, b := range tar {
		if name != "index.json" && name != "oci-layout" {
			require.Equal(t, b, layoutFile(t, dir, name))
		}
	}
	ref := serve(t) + "/test/app:1"
	_, err = push(t, dir, ref)
	require.NoError(t, err)
	require.Equal(t, result.Digest, pushed(t, ref))
}

func TestOCIDirectoryUpdatesOnlyTheNamedTag(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "keep"), []byte("unchanged"), 0o644))
	old, err := FromScratch().Containerize(t.Context(), ToOCI(dir, WithImageName("app:one"), WithAdditionalTag("two")))
	require.NoError(t, err)
	_, err = FromImage(OCISource(dir)).Containerize(t.Context(), ToOCI(t.TempDir()))
	require.NoError(t, err)
	next, err := FromScratch().SetEntrypoint("/new").Containerize(t.Context(), ToOCI(dir, WithImageName("app:one")))
	require.NoError(t, err)
	require.NotEqual(t, old.Digest, next.Digest)
	require.Equal(t, "unchanged", string(layoutFile(t, dir, "keep")))
	var idx v1.IndexManifest
	require.NoError(t, json.Unmarshal(layoutFile(t, dir, "index.json"), &idx))
	require.Len(t, idx.Manifests, 2)
	require.Equal(t, old.Digest, idx.Manifests[0].Digest)
	require.Equal(t, next.Digest, idx.Manifests[1].Digest)
	require.Equal(t, "docker.io/library/app:one", idx.Manifests[1].Annotations[imageName])
	require.Equal(t, "one", idx.Manifests[1].Annotations[refName])
	_, err = FromImage(OCISource(dir)).Containerize(t.Context(), ToOCI(t.TempDir()))
	require.ErrorContains(t, err, "multiple named images")
	_, err = FromScratch().SetEntrypoint("/other").Containerize(t.Context(), ToOCI(dir, WithImageName("app:two")))
	require.NoError(t, err)
	require.FileExists(t, filepath.Join(dir, blobPath(old.Digest)))
}

func TestOCIDirectoryFailedExportKeepsIndex(t *testing.T) {
	dir := t.TempDir()
	_, err := FromScratch().Containerize(t.Context(), ToOCI(dir))
	require.NoError(t, err)
	previous := layoutFile(t, dir, "index.json")
	marker := filepath.Join(dir, "oci-layout")
	require.NoError(t, os.Remove(marker))
	require.NoError(t, os.Mkdir(marker, 0o755))
	_, err = FromScratch().SetEntrypoint("/new").Containerize(t.Context(), ToOCI(dir))
	require.Error(t, err)
	require.Equal(t, previous, layoutFile(t, dir, "index.json"))
	matches, err := filepath.Glob(filepath.Join(dir, ".gib-*"))
	require.NoError(t, err)
	require.Empty(t, matches)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "index.json"), []byte("bad index"), 0o644))
	_, err = FromScratch().Containerize(t.Context(), ToOCI(dir))
	require.ErrorContains(t, err, "index.json")
	require.Equal(t, "bad index", string(layoutFile(t, dir, "index.json")))
}

func TestOCIDirectoryMultiPlatform(t *testing.T) {
	dir := t.TempDir()
	built, err := FromScratch().AddPlatform("amd64", "linux").AddPlatform("arm64", "linux").Containerize(t.Context(), ToOCI(dir))
	require.NoError(t, err)
	idx, err := layout.ImageIndexFromPath(dir)
	require.NoError(t, err)
	child, err := idx.ImageIndex(built.Digest)
	require.NoError(t, err)
	m, err := child.IndexManifest()
	require.NoError(t, err)
	require.Len(t, m.Manifests, 2)
	require.Equal(t, types.OCIImageIndex, m.MediaType)
	ref := serve(t) + "/test/multi:v1"
	_, err = push(t, dir, ref)
	require.NoError(t, err)
	require.Equal(t, built.Digest, pushed(t, ref))
	var paths []string
	for _, arch := range []string{"amd64", "arm64"} {
		out := t.TempDir()
		_, err := FromImage(OCISource(dir)).AddPlatform(arch, "linux").Containerize(t.Context(), ToOCI(out))
		require.NoError(t, err)
		paths = append(paths, out)
		if arch == "arm64" {
			fromTar, err := FromImage(TarSource(tarDir(t, dir), WithIndexPlatforms(Platform{OS: "linux", Architecture: arch}))).Containerize(t.Context(), ToOCI(t.TempDir()))
			require.NoError(t, err)
			require.Equal(t, m.Manifests[1].Digest, fromTar.Digest)
		}
	}
	combined, err := ToRegistry(ref, WithAllowInsecureRegistries(true)).PushIndex(t.Context(), paths)
	require.NoError(t, err)
	require.Equal(t, combined.Digest, pushed(t, ref))
	require.Equal(t, built.Digest, combined.Digest)
}

func TestOCIDirectoryUnnamedAndExplicitPlatform(t *testing.T) {
	dir := t.TempDir()
	_, err := FromScratch().AddPlatform("arm64", "linux").Containerize(t.Context(), ToOCI(dir))
	require.NoError(t, err)
	var idx v1.IndexManifest
	require.NoError(t, json.Unmarshal(layoutFile(t, dir, "index.json"), &idx))
	require.Len(t, idx.Manifests, 1)
	d := idx.Manifests[0]
	require.Empty(t, d.ArtifactType)
	require.Equal(t, "latest", d.Annotations[refName])
	require.NotContains(t, d.Annotations, imageName)
	require.Equal(t, "1970-01-01T00:00:00Z", d.Annotations["org.opencontainers.image.created"])
	// A Buildx index can also name a provenance manifest with no runnable platform.
	idx.Manifests = append(idx.Manifests, v1.Descriptor{
		Digest: d.Digest, MediaType: d.MediaType, Platform: &v1.Platform{OS: "unknown", Architecture: "unknown"},
		Annotations: map[string]string{"vnd.docker.reference.type": "attestation-manifest"},
	})
	idx.Manifests[0].Annotations = nil
	raw, err := json.Marshal(idx)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "index.json"), raw, 0o644))
	requested := WithIndexPlatforms(Platform{Architecture: "amd64", OS: "linux"})
	for _, src := range []ImageSource{OCISource(dir, requested), TarSource(tarDir(t, dir), requested)} {
		result, err := FromImage(src).Containerize(t.Context(), ToOCI(t.TempDir()))
		require.NoError(t, err)
		require.Equal(t, d.Digest, result.Digest)
	}
}

func TestOCIDirectoryConcurrentTags(t *testing.T) {
	dir := t.TempDir()
	tags := []string{"one", "two", "three", "four", "five", "six", "seven", "eight"}
	results := make(chan error, len(tags))
	for _, tag := range tags {
		go func() {
			_, err := FromScratch().Containerize(t.Context(), ToOCI(dir, WithImageName("app:"+tag)))
			results <- err
		}()
	}
	for range tags {
		require.NoError(t, <-results)
	}
	var idx v1.IndexManifest
	require.NoError(t, json.Unmarshal(layoutFile(t, dir, "index.json"), &idx))
	var names []string
	for _, d := range idx.Manifests {
		names = append(names, d.Annotations[refName])
	}
	require.ElementsMatch(t, tags, names)
	require.NoFileExists(t, filepath.Join(dir, "index.json.lock"))
}

func TestOCIDirectoryRefusesInvalidDestinations(t *testing.T) {
	file := filepath.Join(t.TempDir(), "existing")
	require.NoError(t, os.WriteFile(file, []byte("keep"), 0o644))
	for _, dir := range []string{"", file} {
		_, err := FromScratch().Containerize(t.Context(), ToOCI(dir))
		require.Error(t, err)
	}
	require.Equal(t, "keep", string(layoutFile(t, filepath.Dir(file), "existing")))
	dir := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir, "blobs")); err != nil {
		t.Skip(err)
	}
	_, err := FromScratch().Containerize(t.Context(), ToOCI(dir))
	require.Error(t, err)
	require.NoDirExists(t, filepath.Join(outside, "sha256"))
}

func TestOCIDirectoryKeepsBaseCompression(t *testing.T) {
	raw := make([]byte, 1024) // an empty tar stream
	zstd, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(raw)), nil }, tarball.WithCompression(compression.ZStd), tarball.WithMediaType(types.OCILayerZStd))
	require.NoError(t, err)
	base, err := mutate.AppendLayers(empty.Image, zstd, staticlayer.NewLayer(raw, types.OCIUncompressedLayer))
	require.NoError(t, err)
	base = mutate.MediaType(base, types.OCIManifestSchema1)
	src := t.TempDir()
	_, err = layout.Write(src, mutate.AppendManifests(empty.Index, mutate.IndexAddendum{Add: base}))
	require.NoError(t, err)
	builder := FromImage(OCISource(src))
	out := t.TempDir()
	result, err := builder.Containerize(t.Context(), ToOCI(out))
	require.NoError(t, err)
	var manifest v1.Manifest
	require.NoError(t, json.Unmarshal(layoutFile(t, out, blobPath(result.Digest)), &manifest))
	original, err := base.Manifest()
	require.NoError(t, err)
	require.Len(t, manifest.Layers, len(original.Layers))
	for i, d := range original.Layers {
		require.Equal(t, d.MediaType, manifest.Layers[i].MediaType)
		require.Equal(t, d.Digest, manifest.Layers[i].Digest)
		require.Equal(t, d.Size, manifest.Layers[i].Size)
	}
	docker := filepath.Join(t.TempDir(), "docker.tar")
	_, err = builder.Containerize(t.Context(), ToTar(docker))
	require.NoError(t, err)
	names, data := entries(t, docker)
	require.Greater(t, len(names), 2)
	for _, name := range names[:len(names)-2] {
		reader, err := gzip.NewReader(bytes.NewReader(data[name]))
		require.NoError(t, err)
		got, err := io.ReadAll(reader)
		require.NoError(t, err)
		require.NoError(t, reader.Close())
		require.Equal(t, raw, got)
	}
}
