package gib

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pushPlatforms pushes an index of a random image for each platform to ref
// and returns its digest.
func pushPlatforms(t *testing.T, ref string, platforms ...v1.Platform) string {
	t.Helper()
	var idx v1.ImageIndex = empty.Index
	for _, p := range platforms {
		img, err := random.Image(64, 2)
		require.NoError(t, err)
		img, err = mutate.ConfigFile(img, &v1.ConfigFile{OS: p.OS, Architecture: p.Architecture})
		require.NoError(t, err)
		idx = mutate.AppendManifests(idx, mutate.IndexAddendum{Add: img, Descriptor: v1.Descriptor{Platform: &p}})
	}
	r, err := name.ParseReference(ref)
	require.NoError(t, err)
	require.NoError(t, remote.WriteIndex(r, idx))
	d, err := idx.Digest()
	require.NoError(t, err)
	return d.String()
}

// cranePulled is what crane 0.22.1 writes for `crane pull --platform
// platform -- ref path`, its image read from where.
func cranePulled(t *testing.T, ref, where string, platform v1.Platform) []byte {
	t.Helper()
	r, err := name.ParseReference(where)
	require.NoError(t, err)
	desc, err := remote.Get(r, remote.WithPlatform(platform))
	require.NoError(t, err)
	img, err := desc.Image()
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "crane.tar")
	require.NoError(t, crane.MultiSave(map[string]v1.Image{ref: img}, path))
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	return b
}

func pulled(t *testing.T, ref string, platform v1.Platform) ([]byte, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "gib.tar")
	if err := Pull(context.Background(), ref, &platform, path, nil); err != nil {
		return nil, err
	}
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	return b, nil
}

var arm64 = v1.Platform{OS: "linux", Architecture: "arm64"}

func TestPull_WritesWhatCraneWrites(t *testing.T) {
	isolated(t)
	origin := serve(t)
	digest := pushPlatforms(t, origin+"/acme/base:1", v1.Platform{OS: "linux", Architecture: "amd64"}, arm64)
	ref := origin + "/acme/base@" + digest

	got, err := pulled(t, ref, arm64)

	require.NoError(t, err)
	assert.Equal(t, cranePulled(t, ref, ref, arm64), got)
}

func TestPull_TakesTheBytesFromTheMirrorRegistriesConfNames(t *testing.T) {
	isolated(t)
	origin, mirror := serve(t), serve(t)
	digest := pushPlatforms(t, mirror+"/cache/acme/base:1", arm64)
	ref := origin + "/acme/base@" + digest

	_, err := pulled(t, ref, arm64)
	require.Error(t, err, "control: the origin holds no such image")

	registriesConf(t, mirrored(origin, mirror+"/cache"))
	got, err := pulled(t, ref, arm64)

	require.NoError(t, err)
	assert.Equal(t, cranePulled(t, ref, mirror+"/cache/acme/base@"+digest, arm64), got,
		"the tarball names the image as written, whichever registry its bytes came from")
}

// lying is a registry that answers every manifest asked for by digest
// with the manifest of the image it holds at tag.
func lying(t *testing.T, tag string) string {
	t.Helper()
	reg := registry.New()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if i := strings.Index(r.URL.Path, "/manifests/sha256:"); i >= 0 && r.Method == http.MethodGet {
			r = r.Clone(r.Context())
			r.URL.Path = r.URL.Path[:i] + "/manifests/" + tag
		}
		reg.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://")
}

func TestPull_VerifiesWhatAMirrorAnswersByItsDigest(t *testing.T) {
	isolated(t)
	origin, mirror := serve(t), lying(t, "other")
	digest := pushPlatforms(t, origin+"/acme/base:1", arm64)
	pushPlatforms(t, mirror+"/acme/base:other", arm64)
	ref := origin + "/acme/base@" + digest
	registriesConf(t, mirrored(origin, mirror))
	var l logs

	path := filepath.Join(t.TempDir(), "gib.tar")
	err := Pull(context.Background(), ref, &arm64, path, l.handle)

	require.NoError(t, err, "the origin holds the image the mirror lied about")
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, cranePulled(t, ref, ref, arm64), got)
	assert.Contains(t, strings.Join(l.at(LevelDebug), "\n"), "does not match requested digest")
}

func TestPull_RefusesAMirrorsAnswerThatIsNotTheImage(t *testing.T) {
	isolated(t)
	origin, mirror := serve(t), lying(t, "other")
	digest := pushPlatforms(t, origin+"/acme/base:1", arm64)
	pushPlatforms(t, mirror+"/acme/base:other", arm64)
	ref := "registry.invalid/acme/base@" + digest
	registriesConf(t, mirrored("registry.invalid", mirror))

	_, err := pulled(t, ref, arm64)

	assert.ErrorContains(t, err, "does not match requested digest")
}

func TestPull_RefusesAPlatformTheIndexDoesNotHold(t *testing.T) {
	isolated(t)
	origin := serve(t)
	digest := pushPlatforms(t, origin+"/acme/base:1", arm64)

	_, err := pulled(t, origin+"/acme/base@"+digest, v1.Platform{OS: "linux", Architecture: "s390x"})

	assert.ErrorContains(t, err, "no child with platform linux/s390x")
}

// blobless is a registry that holds what is pushed to it and gives no
// blob back.
func blobless(t *testing.T) string {
	t.Helper()
	reg := registry.New()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/blobs/") {
			http.NotFound(w, r)
			return
		}
		reg.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://")
}

func TestPull_TakesAnImageNamedByItsDigestFromTheNextPlaceWhereOneLacksPartOfIt(t *testing.T) {
	isolated(t)
	origin, mirror := serve(t), blobless(t)
	img, err := random.Image(64, 2)
	require.NoError(t, err)
	for _, at := range []string{origin, mirror} {
		r, err := name.ParseReference(at + "/acme/base:1")
		require.NoError(t, err)
		require.NoError(t, remote.Write(r, img))
	}
	d, err := img.Digest()
	require.NoError(t, err)
	registriesConf(t, mirrored(origin, mirror))

	pinned := origin + "/acme/base@" + d.String()
	got, err := pulled(t, pinned, arm64)
	require.NoError(t, err)
	assert.Equal(t, cranePulled(t, pinned, pinned, arm64), got)

	_, err = pulled(t, origin+"/acme/base:1", arm64)
	assert.Error(t, err, "control: a tag is pulled from the place whose manifest was taken, or not at all")
}

func TestPull_ReachesAPlaceRegistriesConfDoesNotSayIsInsecureOverTLSAlone(t *testing.T) {
	isolated(t)
	origin := serve(t)
	digest := pushPlatforms(t, origin+"/acme/base:1", arm64)
	ref := origin + "/acme/base@" + digest

	_, err := pulled(t, ref, arm64)
	require.NoError(t, err, "control: crane reaches the loopback over plain HTTP where registries.conf says nothing of it")

	registriesConf(t, fmt.Sprintf("[[registry]]\nlocation = %q\n", origin))
	_, err = pulled(t, ref, arm64)

	var insecure *InsecureRegistryError
	assert.ErrorAs(t, err, &insecure)
}
