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

func TestBuildFileRejectsAnUnavailableDockerSavePlatform(t *testing.T) {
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

	_, err = buildOn(t, dir, "tar://"+base, "arm64")
	require.ErrorContains(t, err, "linux/arm64")
}

func TestBuildFilePlatformsForPackedAndUnpackedLayouts(t *testing.T) {
	for _, test := range []struct {
		name            string
		images          []string
		requested, want string
	}{
		{"infer arm64", []string{"arm64"}, "", "arm64"},
		{"match arm64", []string{"arm64"}, "arm64", "arm64"},
		{"missing arm64", []string{"amd64"}, "arm64", ""},
		{"missing amd64", []string{"arm64"}, "amd64", ""},
		{"default amd64", []string{"arm64", "amd64"}, "", "amd64"},
		{"missing s390x", []string{"amd64", "arm64"}, "s390x", ""},
		{"select amd64", []string{"amd64", "arm64"}, "amd64", "amd64"},
		{"select arm64", []string{"amd64", "arm64"}, "arm64", "arm64"},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			layout, archive := multiArch(t, dir, test.images...)
			for _, source := range []string{"tar://" + archive, "oci://" + layout} {
				got, err := buildOn(t, dir, source, test.requested)
				if test.want == "" {
					require.ErrorContains(t, err, test.requested, source)
					continue
				}
				require.NoError(t, err, source)
				assert.Equal(t, "linux/"+test.want, got, source)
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

func buildOn(t *testing.T, dir, base, arch string) (string, error) {
	t.Helper()
	yaml := "apiVersion: jib/v1alpha1\nkind: BuildFile\nfrom:\n  image: " + base + "\n"
	if arch != "" {
		yaml += "  platforms: [{architecture: " + arch + ", os: linux}]\n"
	}
	spec, err := buildfile.ParseBytes([]byte(yaml), nil)
	require.NoError(t, err)
	b, err := buildfile.Convert(spec, dir, nil)
	require.NoError(t, err)
	out := filepath.Join(t.TempDir(), "image.tar")
	_, err = b.Containerize(context.Background(), gib.ToTar(out, gib.WithTarImageName("app")))
	if err != nil {
		require.NoFileExists(t, out)
		return "", err
	}
	built, err := tarball.ImageFromPath(out, nil)
	require.NoError(t, err)
	c, err := built.ConfigFile()
	require.NoError(t, err)
	return c.OS + "/" + c.Architecture, nil
}
