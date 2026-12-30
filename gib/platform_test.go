package gib

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These are Jib's platform rules, from its PlatformChecker,
// PullBaseImageStep and StepsRunner: what Jib builds, gib builds the
// same; where Jib refuses, gib refuses with Jib's message.

func scratchFor(platforms ...string) *ContainerBuilder {
	b := FromScratch().SetEntrypoint("/app")
	for _, p := range platforms {
		b.AddPlatform(p, "linux")
	}
	return b
}

func tarOf(t *testing.T, b *ContainerBuilder) (string, error) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "image.tar")
	_, err := b.Containerize(context.Background(), ToTar(file, WithTarImageName("acme/app:1"), WithAllowInsecureRegistries(true)))
	return file, err
}

func platformOf(t *testing.T, img v1.Image) string {
	t.Helper()
	cfg, err := img.ConfigFile()
	require.NoError(t, err)
	return cfg.OS + "/" + cfg.Architecture
}

func TestPlatform_ScratchIsBuiltForThePlatformNamed(t *testing.T) {
	for want, platforms := range map[string][]string{"linux/amd64": nil, "linux/arm64": {"arm64"}} {
		file, err := tarOf(t, scratchFor(platforms...))
		require.NoError(t, err)
		img, err := tarball.ImageFromPath(file, nil)
		require.NoError(t, err)
		assert.Equal(t, want, platformOf(t, img))
	}
}

func TestPlatform_ATarballTargetTakesOnePlatform(t *testing.T) {
	_, err := tarOf(t, scratchFor("amd64", "arm64"))
	require.EqualError(t, err, "multi-platform image building not supported when building a local tar image")
}

func TestPlatform_ASingleImageBaseIsForOnePlatform(t *testing.T) {
	base, err := tarOf(t, scratchFor("arm64"))
	require.NoError(t, err)

	_, err = tarOf(t, FromImage(TarSource(base)).AddPlatform("arm64", "linux").AddPlatform("amd64", "linux"))
	require.ErrorContains(t, err, "cannot build for multiple platforms since the base image '"+base+"' is not a manifest list.")
}

func TestPlatform_ASingleImageBaseOfAnotherNamedPlatformIsRefused(t *testing.T) {
	base, err := tarOf(t, scratchFor("amd64"))
	require.NoError(t, err)

	_, err = tarOf(t, FromImage(TarSource(base)).AddPlatform("arm64", "linux"))
	require.ErrorContains(t, err, "the configured platform (arm64/linux) doesn't match the platform (amd64/linux) of the base image ("+base+")")
}

func TestPlatform_ASingleImageBaseIsKeptForTheDefaultPlatform(t *testing.T) {
	base, err := tarOf(t, scratchFor("arm64"))
	require.NoError(t, err)

	for _, b := range []*ContainerBuilder{FromImage(TarSource(base)), FromImage(TarSource(base)).AddPlatform("amd64", "linux")} {
		file, err := tarOf(t, b.SetEntrypoint("/app"))
		require.NoError(t, err)
		img, err := tarball.ImageFromPath(file, nil)
		require.NoError(t, err)
		assert.Equal(t, "linux/arm64", platformOf(t, img))
	}
}

// listBase pushes a manifest list of archs and returns its reference.
func listBase(t *testing.T, archs ...string) string {
	t.Helper()
	ref := serve(t) + "/acme/base:1"
	r, err := name.ParseReference(ref)
	require.NoError(t, err)
	require.NoError(t, remote.WriteIndex(r, index(t, archs...)))
	return ref
}

func TestPlatform_AManifestListBaseGivesThePlatformNamed(t *testing.T) {
	file, err := tarOf(t, From(listBase(t, "amd64", "arm64")).AddPlatform("arm64", "linux").SetEntrypoint("/app"))
	require.NoError(t, err)
	img, err := tarball.ImageFromPath(file, nil)
	require.NoError(t, err)
	assert.Equal(t, "linux/arm64", platformOf(t, img))
}

func TestPlatform_AManifestListWithoutThePlatformIsRefused(t *testing.T) {
	ref := listBase(t, "amd64")
	_, err := tarOf(t, From(ref).AddPlatform("arm64", "linux"))
	require.ErrorContains(t, err, ref+" is a manifest list, but the list does not contain an image for architecture=arm64, os=linux.")
}

// pushedList pushes b to a registry and reads back what its tags name.
func pushedList(t *testing.T, b *ContainerBuilder, tags ...string) (*Container, map[string]*remote.Descriptor) {
	t.Helper()
	ref := serve(t) + "/acme/app:1"
	opts := []ContainerizerOption{WithAllowInsecureRegistries(true)}
	for _, tag := range tags {
		opts = append(opts, WithAdditionalTag(tag))
	}
	c, err := b.Containerize(context.Background(), ToRegistry(ref, opts...))
	require.NoError(t, err)
	out := map[string]*remote.Descriptor{}
	for _, tag := range append([]string{"1"}, tags...) {
		r, err := name.ParseReference(ref[:len(ref)-1] + tag)
		require.NoError(t, err)
		d, err := remote.Get(r)
		require.NoError(t, err)
		out[tag] = d
	}
	return c, out
}

func TestPlatform_SeveralPlatformsArePushedAsAManifestList(t *testing.T) {
	c, got := pushedList(t, FromScratch().AddPlatform("amd64", "linux").AddPlatform("arm64", "linux").SetEntrypoint("/app"), "latest")

	for _, d := range got {
		assert.Equal(t, types.DockerManifestList, d.MediaType)
		assert.Equal(t, c.Digest, d.Digest)
	}
	assert.Equal(t, c.Digest, c.ImageID, "Jib reports the list's digest as the image ID")
	idx, err := got["1"].ImageIndex()
	require.NoError(t, err)
	m, err := idx.IndexManifest()
	require.NoError(t, err)
	require.Len(t, m.Manifests, 2)
	for i, arch := range []string{"amd64", "arm64"} {
		d := m.Manifests[i]
		assert.Equal(t, types.DockerManifestSchema2, d.MediaType)
		assert.Equal(t, &v1.Platform{OS: "linux", Architecture: arch}, d.Platform)
		img, err := idx.Image(d.Digest)
		require.NoError(t, err)
		assert.Equal(t, "linux/"+arch, platformOf(t, img))
	}
}

func TestPlatform_SeveralPlatformsOfAManifestListBaseArePushedAsAManifestList(t *testing.T) {
	_, got := pushedList(t, From(listBase(t, "amd64", "arm64")).AddPlatform("amd64", "linux").AddPlatform("arm64", "linux").SetEntrypoint("/app"))

	idx, err := got["1"].ImageIndex()
	require.NoError(t, err)
	m, err := idx.IndexManifest()
	require.NoError(t, err)
	require.Len(t, m.Manifests, 2)
	img, err := idx.Image(m.Manifests[1].Digest)
	require.NoError(t, err)
	assert.Equal(t, "linux/arm64", platformOf(t, img))
}

// Jib builds no OCI image index; gib pushes OCI-format images of several
// platforms as one.
func TestPlatform_SeveralOCIFormatPlatformsArePushedAsAnOCIIndex(t *testing.T) {
	_, got := pushedList(t, scratchFor("amd64", "arm64").SetFormat(OCIFormat))
	assert.Equal(t, types.OCIImageIndex, got["1"].MediaType)
}

// A multi-arch tarball, as apko writes one, is a base like a manifest
// list: each platform is built on its own image. Jib reads no such
// tarball; gib does.
func TestPlatform_AMultiArchTarballBaseGivesEachPlatformItsImage(t *testing.T) {
	base := apkoTar(t, index(t, "amd64", "arm64"))

	for _, arch := range []string{"amd64", "arm64"} {
		file, err := tarOf(t, FromImage(TarSource(base)).AddPlatform(arch, "linux").SetEntrypoint("/app"))
		require.NoError(t, err)
		img, err := tarball.ImageFromPath(file, nil)
		require.NoError(t, err)
		assert.Equal(t, "linux/"+arch, platformOf(t, img))
	}

	_, got := pushedList(t, FromImage(TarSource(base)).AddPlatform("amd64", "linux").AddPlatform("arm64", "linux").SetEntrypoint("/app"))
	idx, err := got["1"].ImageIndex()
	require.NoError(t, err)
	m, err := idx.IndexManifest()
	require.NoError(t, err)
	assert.Len(t, m.Manifests, 2)
}

func TestPlatform_NestedIndexSelectsTheSameImagePackedOrUnpacked(t *testing.T) {
	dir := t.TempDir()
	built := buildOCI(t, scratchFor("amd64", "arm64"), dir)
	idx, err := layout.ImageIndexFromPath(dir)
	require.NoError(t, err)
	child, err := idx.ImageIndex(built.Digest)
	require.NoError(t, err)
	m, err := child.IndexManifest()
	require.NoError(t, err)
	require.Len(t, m.Manifests, 2)
	assert.Equal(t, types.OCIImageIndex, m.MediaType)
	arm := WithIndexPlatforms(Platform{OS: "linux", Architecture: "arm64"})
	for _, src := range []ImageSource{TarSource(tarDir(t, dir), arm), OCISource(dir, arm)} {
		result := buildOCI(t, FromImage(src), t.TempDir())
		assert.Equal(t, m.Manifests[1].Digest, result.Digest)
	}
}

func TestPlatform_AttestationsDoNotCountAsAnotherPlatform(t *testing.T) {
	dir := t.TempDir()
	built := buildOCI(t, scratchFor("arm64"), dir)
	idx := ociIndex(t, dir)
	idx.Manifests = append(idx.Manifests, v1.Descriptor{
		Digest: built.ImageID, MediaType: types.OCIManifestSchema1,
		Platform:    &v1.Platform{OS: "unknown", Architecture: "unknown"},
		Annotations: map[string]string{"vnd.docker.reference.type": "attestation-manifest"},
	})
	raw, err := json.Marshal(idx)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "index.json"), raw, 0o644))
	amd := WithIndexPlatforms(Platform{OS: "linux", Architecture: "amd64"})
	for _, src := range []ImageSource{OCISource(dir, amd), TarSource(tarDir(t, dir), amd)} {
		result := buildOCI(t, FromImage(src), t.TempDir())
		assert.Equal(t, built.Digest, result.Digest)
	}
}

func TestPlatform_NamedImagesOnDifferentPlatformsAreSelectable(t *testing.T) {
	dir := t.TempDir()
	buildOCI(t, scratchFor("amd64"), dir, WithImageName("app:amd64"))
	arm := buildOCI(t, scratchFor("arm64"), dir, WithImageName("app:arm64"))
	selectArm := WithIndexPlatforms(Platform{OS: "linux", Architecture: "arm64"})
	for _, src := range []ImageSource{OCISource(dir, selectArm), TarSource(tarDir(t, dir), selectArm)} {
		got := buildOCI(t, FromImage(src), t.TempDir())
		assert.Equal(t, arm.Digest, got.Digest)
	}
}
