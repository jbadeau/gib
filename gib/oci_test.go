package gib

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func layoutFile(t *testing.T, dir, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, name))
	require.NoError(t, err)
	return b
}

func ociIndex(t *testing.T, dir string) v1.IndexManifest {
	t.Helper()
	var idx v1.IndexManifest
	require.NoError(t, json.Unmarshal(layoutFile(t, dir, "index.json"), &idx))
	return idx
}

func buildOCI(t *testing.T, b *ContainerBuilder, dir string, opts ...ContainerizerOption) *Container {
	t.Helper()
	result, err := b.Containerize(t.Context(), ToOCI(dir, opts...))
	require.NoError(t, err)
	return result
}

func TestOCI_DirectoryAndTarHaveTheSameManifestAndBlobs(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "out", "app")
	result := buildOCI(t, helloBuilder(t), dir, WithImageName("acme/app:1"))
	_, files := entries(t, built(t, OCIFormat))
	var idx v1.IndexManifest
	require.NoError(t, json.Unmarshal(files["index.json"], &idx))
	require.Len(t, idx.Manifests, 1)
	written := ociIndex(t, dir).Manifests
	require.Len(t, written, 1)
	assert.Equal(t, idx.Manifests[0].Digest, written[0].Digest)
	assert.Equal(t, written[0].Digest, result.Digest)
	assert.False(t, result.ImagePushed)
	for name, data := range files {
		if name != "index.json" && name != "oci-layout" {
			assert.Equal(t, data, layoutFile(t, dir, name), name)
		}
	}
}

func TestOCI_RebuildRepairsCorruptBlobsOfTheSameSize(t *testing.T) {
	dir := t.TempDir()
	b := helloBuilder(t)
	result := buildOCI(t, b, dir)
	before := layoutFile(t, dir, "index.json")
	_, blobs := entries(t, built(t, OCIFormat))
	delete(blobs, "index.json")
	delete(blobs, "oci-layout")
	for name, data := range blobs {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), bytes.Repeat([]byte{'x'}, len(data)), 0o644))
	}
	_, err := FromImage(OCISource(dir)).Containerize(t.Context(), ToOCI(t.TempDir()))
	require.ErrorContains(t, err, "expected blob")
	assert.Equal(t, result, buildOCI(t, b, dir))
	assert.Equal(t, before, layoutFile(t, dir, "index.json"))
	for name, data := range blobs {
		assert.Equal(t, data, layoutFile(t, dir, name), name)
	}
}

func TestOCI_UnnamedImageUsesLatest(t *testing.T) {
	dir := t.TempDir()
	buildOCI(t, FromScratch(), dir)
	manifests := ociIndex(t, dir).Manifests
	require.Len(t, manifests, 1)
	d := manifests[0]
	assert.Empty(t, d.ArtifactType)
	assert.Equal(t, "latest", d.Annotations[refName])
	assert.NotContains(t, d.Annotations, imageName)
	assert.Equal(t, "1970-01-01T00:00:00Z", d.Annotations["org.opencontainers.image.created"])
}

func TestOCI_RebuildUpdatesOnlyTheNamedTag(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "keep"), []byte("unchanged"), 0o644))
	old := buildOCI(t, FromScratch(), dir, WithImageName("app:one"), WithAdditionalTag("two"))
	next := buildOCI(t, FromScratch().SetEntrypoint("/new"), dir, WithImageName("app:one"))
	manifests := ociIndex(t, dir).Manifests
	require.Len(t, manifests, 2)
	assert.NotEqual(t, old.Digest, next.Digest)
	assert.Equal(t, old.Digest, manifests[0].Digest)
	assert.Equal(t, next.Digest, manifests[1].Digest)
	assert.Equal(t, "docker.io/library/app:one", manifests[1].Annotations[imageName])
	assert.Equal(t, "one", manifests[1].Annotations[refName])
	buildOCI(t, FromScratch().SetEntrypoint("/other"), dir, WithImageName("app:two"))
	assert.FileExists(t, filepath.Join(dir, blobPath(old.Digest)))
	assert.Equal(t, "unchanged", string(layoutFile(t, dir, "keep")))
}

func TestOCISource_TagsMustIdentifyOneImage(t *testing.T) {
	dir := t.TempDir()
	buildOCI(t, FromScratch(), dir, WithImageName("app:one"), WithAdditionalTag("two"))
	buildOCI(t, FromImage(OCISource(dir)), t.TempDir())
	buildOCI(t, FromScratch().SetEntrypoint("/new"), dir, WithImageName("app:one"))
	_, err := FromImage(OCISource(dir)).Containerize(t.Context(), ToOCI(t.TempDir()))
	require.ErrorContains(t, err, "multiple named images")
}

func TestOCI_FailedExportKeepsThePreviousIndex(t *testing.T) {
	dir := t.TempDir()
	buildOCI(t, FromScratch(), dir)
	previous := layoutFile(t, dir, "index.json")
	marker := filepath.Join(dir, "oci-layout")
	require.NoError(t, os.Remove(marker))
	require.NoError(t, os.Mkdir(marker, 0o755))
	_, err := FromScratch().SetEntrypoint("/new").Containerize(t.Context(), ToOCI(dir))
	require.Error(t, err)
	assert.Equal(t, previous, layoutFile(t, dir, "index.json"))
	matches, err := filepath.Glob(filepath.Join(dir, ".gib-*"))
	require.NoError(t, err)
	assert.Empty(t, matches)
}

func TestOCI_RefusesToOverwriteAMalformedIndex(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "index.json"), []byte("bad index"), 0o644))
	_, err := FromScratch().Containerize(t.Context(), ToOCI(dir))
	require.ErrorContains(t, err, "index.json")
	assert.Equal(t, "bad index", string(layoutFile(t, dir, "index.json")))
}

func TestOCI_ConcurrentWritersKeepEveryTag(t *testing.T) {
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
	var names []string
	for _, d := range ociIndex(t, dir).Manifests {
		names = append(names, d.Annotations[refName])
	}
	require.ElementsMatch(t, tags, names)
	require.NoFileExists(t, filepath.Join(dir, "index.json.lock"))
}

func TestOCI_RefusesInvalidDestinations(t *testing.T) {
	file := filepath.Join(t.TempDir(), "existing")
	require.NoError(t, os.WriteFile(file, []byte("keep"), 0o644))
	for _, dir := range []string{"", file} {
		_, err := FromScratch().Containerize(t.Context(), ToOCI(dir))
		require.Error(t, err)
	}
	require.Equal(t, "keep", string(layoutFile(t, filepath.Dir(file), "existing")))
}

func TestOCI_BlobWritesStayInsideTheDirectory(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir, "blobs")); err != nil {
		t.Skip(err)
	}
	_, err := FromScratch().Containerize(t.Context(), ToOCI(dir))
	require.Error(t, err)
	require.NoDirExists(t, filepath.Join(outside, "sha256"))
}
