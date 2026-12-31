package gib_test

import (
	"archive/tar"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/jbadeau/gib"
	"github.com/jbadeau/gib/buildfile"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A build file's platforms leave a tarball base of one image alone, as
// Jib's do: the image is built on it as it is.
func TestABuildFilesPlatformsLeaveASingleImageTarballAlone(t *testing.T) {
	dir := t.TempDir()
	img, err := random.Image(64, 1)
	require.NoError(t, err)
	cfg, err := img.ConfigFile()
	require.NoError(t, err)
	cfg = cfg.DeepCopy()
	cfg.OS, cfg.Architecture = "linux", "amd64"
	img, err = mutate.ConfigFile(img, cfg)
	require.NoError(t, err)
	tag, err := name.NewTag("base:1")
	require.NoError(t, err)
	base := filepath.Join(dir, "base.tar")
	require.NoError(t, tarball.WriteToFile(base, tag, img))

	got := buildOn(t, dir, "tar://"+base, "arm64")

	assert.Equal(t, "linux/amd64", got)
}

func TestBuildFilePlatformsForPackedAndUnpackedLayouts(t *testing.T) {
	for _, test := range []struct {
		name            string
		images          []string
		requested, want string
	}{
		{"single amd64", []string{"amd64"}, "arm64", "amd64"},
		{"single arm64", []string{"arm64"}, "amd64", "arm64"},
		{"select amd64", []string{"amd64", "arm64"}, "amd64", "amd64"},
		{"select arm64", []string{"amd64", "arm64"}, "arm64", "arm64"},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			layout, archive := multiArch(t, dir, test.images...)
			for _, source := range []string{"tar://" + archive, "oci://" + layout} {
				assert.Equal(t, "linux/"+test.want, buildOn(t, dir, source, test.requested), source)
			}
		})
	}
}

// multiArch returns the same OCI layout as a directory and a tarball.
func multiArch(t *testing.T, dir string, archs ...string) (string, string) {
	t.Helper()
	idx := mutate.IndexMediaType(empty.Index, types.OCIImageIndex)
	for _, a := range archs {
		img, err := random.Image(64, 1)
		require.NoError(t, err)
		cfg, err := img.ConfigFile()
		require.NoError(t, err)
		cfg = cfg.DeepCopy()
		cfg.OS, cfg.Architecture = "linux", a
		img, err = mutate.ConfigFile(img, cfg)
		require.NoError(t, err)
		idx = mutate.AppendManifests(idx, mutate.IndexAddendum{Add: img, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: a}}})
	}
	lay := filepath.Join(dir, "layout")
	_, err := layout.Write(lay, idx)
	require.NoError(t, err)
	out := filepath.Join(dir, "base.tar")
	f, err := os.Create(out)
	require.NoError(t, err)
	tw := tar.NewWriter(f)
	require.NoError(t, tw.AddFS(os.DirFS(lay)))
	require.NoError(t, tw.Close())
	require.NoError(t, f.Close())
	return lay, out
}

func buildOn(t *testing.T, dir, base, arch string) string {
	t.Helper()
	file := filepath.Join(dir, "jib.yaml")
	require.NoError(t, os.WriteFile(file, []byte("apiVersion: jib/v1alpha1\nkind: BuildFile\nfrom:\n  image: "+base+
		"\n  platforms: [{architecture: "+arch+", os: linux}]\n"), 0o644))
	spec, err := buildfile.Parse(file, nil)
	require.NoError(t, err)
	b, err := buildfile.Convert(spec, dir, nil)
	require.NoError(t, err)
	out := filepath.Join(t.TempDir(), "image.tar")
	_, err = b.Containerize(context.Background(), gib.ToTar(out, gib.WithTarImageName("app")))
	require.NoError(t, err)
	built, err := tarball.ImageFromPath(out, nil)
	require.NoError(t, err)
	c, err := built.ConfigFile()
	require.NoError(t, err)
	return c.OS + "/" + c.Architecture
}
