package gib

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// registriesConf makes conf the registries.conf gib reads, named as
// containers/image names it, by CONTAINERS_REGISTRIES_CONF.
func registriesConf(t *testing.T, conf string) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "registries.conf")
	require.NoError(t, os.WriteFile(file, []byte(conf), 0o600))
	t.Setenv("CONTAINERS_REGISTRIES_CONF", file)
}

// mirrored is a registries.conf that mirrors origin at each of mirrors,
// reached insecurely as the test's registries are, over plain HTTP.
func mirrored(origin string, mirrors ...string) string {
	conf := fmt.Sprintf("[[registry]]\nlocation = %q\ninsecure = true\n", origin)
	for _, m := range mirrors {
		conf += fmt.Sprintf("[[registry.mirror]]\nlocation = %q\ninsecure = true\n", m)
	}
	return conf
}

// recorded is a registry that keeps the query of every request it
// answers.
type recorded struct {
	mu      sync.Mutex
	on      bool
	queries []string
}

// start keeps what is asked from now on.
func (r *recorded) start() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.on = true
}

func serveRecorded(t *testing.T) (string, *recorded) {
	t.Helper()
	rec := &recorded{}
	reg := registry.New()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.mu.Lock()
		if rec.on {
			rec.queries = append(rec.queries, r.URL.RawQuery)
		}
		rec.mu.Unlock()
		reg.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://"), rec
}

func TestRegistrySource_PullsThroughTheMirrorRegistriesConfNames(t *testing.T) {
	isolated(t)
	origin, mirror := serve(t), serve(t)
	ref := origin + "/acme/base:1"
	digest := pushBase(t, mirror+"/cache/acme/base:1")

	_, err := From(ref).Containerize(context.Background(), toTar(t))
	require.Error(t, err, "control: the origin holds no such image")

	registriesConf(t, mirrored(origin, mirror+"/cache"))
	l := &logs{}
	_, err = From(ref).OnLog(l.handle).Containerize(context.Background(), toTar(t))

	require.NoError(t, err, "the mirror holds it beneath its own path")
	assert.Equal(t, []string{"Using base image with digest: " + digest}, l.at(LevelLifecycle))
	assert.Contains(t, l.at(LevelInfo), "pulled manifest from mirror "+mirror+"/cache/acme/base:1")
}

func TestRegistrySource_PullsFromTheOriginWhereNoMirrorHasIt(t *testing.T) {
	isolated(t)
	origin, mirror := serve(t), serve(t)
	ref := origin + "/acme/base:1"
	digest := pushBase(t, ref)
	registriesConf(t, mirrored(origin, "unreachable.invalid", mirror))
	l := &logs{}

	_, err := From(ref).OnLog(l.handle).Containerize(context.Background(), toTar(t))

	require.NoError(t, err)
	assert.Equal(t, []string{"Using base image with digest: " + digest}, l.at(LevelLifecycle))
}

func TestRegistrySource_RefusesARegistryRegistriesConfBlocks(t *testing.T) {
	isolated(t)
	origin := serve(t)
	ref := origin + "/acme/base:1"
	pushBase(t, ref)

	_, err := From(ref).Containerize(context.Background(), toTar(t))
	require.NoError(t, err, "control: the origin is reached where nothing blocks it")

	registriesConf(t, fmt.Sprintf("[[registry]]\nlocation = %q\nblocked = true\n", origin))
	_, err = From(ref).Containerize(context.Background(), toTar(t))

	var blocked *BlockedRegistryError
	require.ErrorAs(t, err, &blocked)
	assert.Equal(t, "registry "+origin+" is blocked in registries.conf", blocked.Error())
}

func TestPullSources_FollowContainersRegistriesConf(t *testing.T) {
	isolated(t)
	digest := "sha256:" + strings.Repeat("a", 64)
	registriesConf(t, `
[[registry]]
prefix = "docker.io"
location = "docker.io"
[[registry.mirror]]
location = "mirror.example/dockerhub"
[[registry.mirror]]
location = "tags.example/dockerhub"
pull-from-mirror = "tag-only"

[[registry]]
location = "ghcr.io"
mirror-by-digest-only = true
[[registry.mirror]]
location = "mirror.example/ghcr"
namespace-proxy = "ghcr.io"
insecure = true

[[registry]]
prefix = "quay.io/acme"
location = "mirror.example/quay-acme"
`)

	refs := func(ref string) []pullSource {
		t.Helper()
		s, err := pullSources(ref)
		require.NoError(t, err)
		return s
	}

	assert.Equal(t, []pullSource{
		{ref: "mirror.example/dockerhub/library/alpine@" + digest, mirror: true},
		{ref: "docker.io/library/alpine@" + digest},
	}, refs("alpine@"+digest), "a short name is Docker Hub's, and a tag-only mirror is skipped for a digest")
	assert.Equal(t, []pullSource{
		{ref: "mirror.example/dockerhub/library/alpine:3", mirror: true},
		{ref: "tags.example/dockerhub/library/alpine:3", mirror: true},
		{ref: "docker.io/library/alpine:3"},
	}, refs("docker.io/library/alpine:3"))
	assert.Equal(t, []pullSource{
		{ref: "mirror.example/ghcr/acme/app@" + digest, mirror: true, insecure: true, namespace: "ghcr.io"},
		{ref: "ghcr.io/acme/app@" + digest},
	}, refs("ghcr.io/acme/app@"+digest))
	assert.Equal(t, []pullSource{{ref: "ghcr.io/acme/app:1"}}, refs("ghcr.io/acme/app:1"),
		"a mirror by digest only is not asked for a tag")
	assert.Equal(t, []pullSource{{ref: "mirror.example/quay-acme/app:1"}}, refs("quay.io/acme/app:1"),
		"a registry's location stands in for its prefix")
	assert.Equal(t, []pullSource{{ref: "registry.example/app:1"}}, refs("registry.example/app:1"),
		"control: a registry registries.conf does not name is pulled from as written")
}

func TestPullSources_ReadTheUsersRegistriesConfWhereNoneIsNamed(t *testing.T) {
	home := isolated(t)
	require.NoError(t, os.Unsetenv("CONTAINERS_REGISTRIES_CONF"))
	dir := filepath.Join(home, ".config", "containers")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "registries.conf"),
		[]byte("[[registry]]\nlocation = \"registry.example\"\n[[registry.mirror]]\nlocation = \"mirror.example\"\n"), 0o600))

	s, err := pullSources("registry.example/app:1")

	require.NoError(t, err)
	assert.Equal(t, []pullSource{
		{ref: "mirror.example/app:1", mirror: true},
		{ref: "registry.example/app:1"},
	}, s)
}

func TestPullSources_RefuseARegistriesConfThatIsNotOne(t *testing.T) {
	isolated(t)
	registriesConf(t, "[[registry]]\nlocation = \n")

	_, err := pullSources("registry.example/app:1")

	assert.ErrorContains(t, err, "registries.conf")
}

func TestRegistrySource_AsksANamespaceProxyForTheNamespace(t *testing.T) {
	isolated(t)
	origin := serve(t)
	mirror, rec := serveRecorded(t)
	pushBase(t, mirror+"/acme/base:1")
	registriesConf(t, mirrored(origin)+fmt.Sprintf("[[registry.mirror]]\nlocation = %q\ninsecure = true\nnamespace-proxy = %q\n", mirror, origin))

	rec.start()

	_, err := From(origin+"/acme/base:1").Containerize(context.Background(), toTar(t))

	require.NoError(t, err)
	rec.mu.Lock()
	defer rec.mu.Unlock()
	require.NotEmpty(t, rec.queries)
	for _, q := range rec.queries {
		v, err := url.ParseQuery(q)
		require.NoError(t, err)
		assert.Equal(t, url.Values{"ns": {origin}}, v, "every request of the mirror names the namespace")
	}
}
