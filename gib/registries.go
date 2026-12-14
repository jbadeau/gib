package gib

import (
	"errors"
	"fmt"
	"net/http"

	dockerref "go.podman.io/image/v5/docker/reference"
	"go.podman.io/image/v5/pkg/sysregistriesv2"
)

// pullSource is one place an image is pulled from: a mirror of its
// registry, or the registry itself, as registries.conf says.
type pullSource struct {
	// ref is the image's reference there, as containers/image writes
	// it: Docker Hub's registry is docker.io.
	ref string
	// mirror is whether this is a mirror, tried before the registry.
	mirror bool
	// configured is whether registries.conf says this place: it is then
	// reached as registries.conf says, over TLS unless it is insecure.
	configured bool
	// insecure is whether the place may be reached over plain HTTP, or
	// over TLS it does not verify.
	insecure bool
	// namespace is the registry a namespace proxy is asked for
	// (registries.conf's namespace-proxy), sent as each request's ns.
	namespace string
}

// BlockedRegistryError is a registry registries.conf blocks: an image of
// it is pulled from nowhere, as containers/image pulls it from nowhere.
type BlockedRegistryError struct{ Registry string }

func (e *BlockedRegistryError) Error() string {
	return "registry " + e.Registry + " is blocked in registries.conf"
}

// pullSources are the places the image ref names is pulled from, in the
// order they are tried, as registries.conf says them
// (containers-registries.conf(5)) and containers/image reads it, with its
// own reader: the file CONTAINERS_REGISTRIES_CONF names, else the user's
// ($XDG_CONFIG_HOME/containers/registries.conf, else
// ~/.config/containers/registries.conf), else the system's
// (/etc/containers/registries.conf), with their registries.conf.d
// drop-ins. The mirrors of the registry the image is of come first, then
// the registry, each at its location; a registry registries.conf does not
// name is pulled from as written. A registry registries.conf blocks is
// refused, and a place it blocks is passed over, as containers/image
// refuses to reach it.
//
// The reference is read as gib reads it, and the image is the same
// wherever it is pulled from: a name with no registry is Docker Hub's,
// as Docker and Jib read it, and never one registries.conf's
// unqualified-search-registries or short-name aliases make of it. Where
// the image is named by its digest, every place names it by that digest,
// and whatever a place answers is held to it.
func pullSources(ref string) ([]pullSource, error) {
	named, err := dockerref.ParseNormalizedNamed(ref)
	if err != nil {
		return nil, &InvalidReferenceError{ref}
	}
	// A long-lived caller is told what the file says now.
	sysregistriesv2.InvalidateCache()
	reg, err := sysregistriesv2.FindRegistry(nil, named.String())
	if err != nil {
		return nil, fmt.Errorf("reading registries.conf: %w", err)
	}
	if reg == nil {
		return []pullSource{{ref: named.String()}}, nil
	}
	if reg.Blocked {
		return nil, &BlockedRegistryError{Registry: reg.Prefix}
	}
	sources, err := reg.PullSourcesFromReference(named)
	if err != nil {
		return nil, fmt.Errorf("reading registries.conf: %w", err)
	}
	digested, _ := named.(dockerref.Canonical)
	var out []pullSource
	var blocked error
	for i, s := range sources {
		if digested != nil {
			at, ok := s.Reference.(dockerref.Canonical)
			if !ok || at.Digest() != digested.Digest() {
				return nil, fmt.Errorf("reading registries.conf: %s names %s by another digest than its own", s.Reference.Name(), named.Name())
			}
		}
		// A place is reached as containers/image reaches it: not where
		// registries.conf blocks it.
		there, err := sysregistriesv2.FindRegistry(nil, s.Reference.String())
		if err != nil {
			return nil, fmt.Errorf("reading registries.conf: %w", err)
		}
		if there != nil && there.Blocked {
			blocked = errors.Join(blocked, &BlockedRegistryError{Registry: there.Prefix})
			continue
		}
		out = append(out, pullSource{
			ref:        s.Reference.String(),
			mirror:     i < len(sources)-1,
			configured: true,
			insecure:   s.Endpoint.Insecure,
			namespace:  s.Endpoint.NamespaceProxy,
		})
	}
	if len(out) == 0 {
		return nil, blocked
	}
	return out, nil
}

// at is the reference src names, as gib reads one, its repository kept
// as registries.conf wrote it.
func (src pullSource) at() (reference, error) {
	named, err := dockerref.ParseNamed(src.ref)
	if err != nil {
		return reference{}, &InvalidReferenceError{src.ref}
	}
	r := reference{registry: dockerref.Domain(named), repository: dockerref.Path(named)}
	if r.registry == "docker.io" {
		r.registry = dockerHub
	}
	if t, ok := named.(dockerref.Tagged); ok {
		r.tag = t.Tag()
	}
	if d, ok := named.(dockerref.Digested); ok {
		r.digest = d.Digest().String()
	}
	return r, nil
}

// namespaced asks a namespace proxy at host for the registry ns, as the
// OCI distribution spec's registry proxying asks it: an ns parameter on
// every request to the proxy, and on none to another host, such as the
// server that issues its tokens.
type namespaced struct {
	host, ns string
	next     http.RoundTripper
}

func (n namespaced) RoundTrip(req *http.Request) (*http.Response, error) {
	if n.ns != "" && req.URL.Host == n.host {
		req = req.Clone(req.Context())
		q := req.URL.Query()
		q.Set("ns", n.ns)
		req.URL.RawQuery = q.Encode()
	}
	return n.next.RoundTrip(req)
}

// secure refuses plain HTTP, which go-containerregistry would otherwise
// use for a registry on the loopback or a private address: a place
// registries.conf says is not insecure is reached over TLS alone, as
// containers/image reaches it.
type secure struct{ next http.RoundTripper }

func (s secure) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme == "http" {
		return nil, &InsecureRegistryError{URL: req.URL.String(), Cause: errors.New("registries.conf does not say the registry is insecure")}
	}
	return s.next.RoundTrip(req)
}
