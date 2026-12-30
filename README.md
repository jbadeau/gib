<p align="center">
  <img src="https://img.shields.io/badge/go-%2300ADD8.svg?style=for-the-badge&logo=go&logoColor=white" alt="Go" />
  <img src="https://img.shields.io/badge/docker-%230db7ed.svg?style=for-the-badge&logo=docker&logoColor=white" alt="Docker" />
  <img src="https://img.shields.io/badge/OCI-%23262261.svg?style=for-the-badge&logo=linux-containers&logoColor=white" alt="OCI" />
</p>

<h1 align="center">Gib</h1>

<p align="center">
  <strong>Build containers. Skip the daemon.</strong>
</p>

<p align="center">
  <a href="#quick-start">Quick Start</a> &nbsp;|&nbsp;
  <a href="#features">Features</a> &nbsp;|&nbsp;
  <a href="#cli-reference">CLI Reference</a> &nbsp;|&nbsp;
  <a href="#go-library">Go Library</a>
</p>

---

## What is Gib?

Gib is a lightweight, daemonless container image builder and a drop-in replacement for [Jib CLI](https://github.com/GoogleContainerTools/jib/tree/master/jib-cli). One static binary, no JVM. Your existing `jib.yaml` files just work.

## Features

- **Drop-in Jib replacement** — 100% compatible with `jib.yaml` build files
- **No runtime dependencies** — builds container images directly, no daemon or JVM needed
- **Go library** — use programmatically in your Go applications
- **Powered by [go-containerregistry](https://github.com/google/go-containerregistry)** — battle-tested container image library
- **Modern CLI** — powered by [Fang](https://github.com/charmbracelet/fang)

## Quick Start

### Install

**With [mise-gib](https://github.com/jbadeau/mise-gib)** (recommended):

```sh
mise plugin install gib https://github.com/jbadeau/mise-gib.git
mise install gib@latest
mise use gib@latest
```

**With `go install`:**

```sh
go install github.com/jbadeau/gib/cmd/gib@latest
```

### Build an image

```sh
gib build --target=my-registry.example.com/my-app:latest
```

### Build to a tar file

```sh
gib build --target=tar://my-image.tar --name=my-app:latest
```

As Jib writes it, a Docker-format image's tarball is a `docker save`
archive naming the image by every tag, and an OCI-format image's is an
OCI image layout, the manifest among its blobs with its exact bytes.
`docker load` reads either, and `gib push` pushes the very manifest the
build wrote.

### Load into the Docker daemon

```sh
gib build --target=docker://my-app:latest
```

The image is loaded into the Docker daemon `DOCKER_HOST` names, as `docker load` would load it.

### Build to an OCI directory

```sh
gib build --target=oci://out/base --name=base:1
gib build --from=oci://out/base --build-file=app.yaml --target=oci://out/app
gib push out/app my-registry.example.com/my-app:1.4.0
```

The `oci://` target always uses OCI media types, even if the build file
defaults to Docker. Gib writes `oci-layout`, `index.json` and `blobs/` so caches can reuse
individual blobs. Rebuilding the same tag keeps other tags and old blobs.
If a build is interrupted, check that no writer is active before removing
a leftover `index.json.lock`.

For `oci://` and `tar://` bases, Gib fails before writing output if any
requested OS and architecture pair is missing. Use `from.platforms` to
request multiple platforms. The `--platform` flag overrides that list
with one platform. With neither set, Gib uses a single image’s own
platform or selects `linux/amd64` from a multi-platform base.

### Push a tarball or OCI directory

```sh
gib push my-image.tar my-registry.example.com/my-app:1.4.0
```

`gib push` publishes an existing image and prints its digest on stdout.
For an OCI directory or tarball it preserves the manifest and blob bytes.

- **OCI image layout** (`index.json`, as `gib build`, `crane pull
  --format=oci` or apko write): an `index.json` naming one image pushes
  that image; one naming an index pushes the index, children and all.
  Blobs are found by their content wherever the tarball keeps them, so
  apko's tarball, whose `index.json` is itself the index of every
  architecture it built, is pushed as that multi-arch index.
- **docker-save archive** (`manifest.json` only): the config and layers
  are pushed as they are, under the Docker schema 2 manifest describing
  them, the manifest `crane push` or a registry pull of `docker load`'s
  image would carry. An archive of compressed layers pushes those bytes;
  one of uncompressed layers has them compressed first, so its digest is
  that of the compressed image.

### Push an image for each platform as one index

```sh
gib build --target=tar://amd64.tar --parameter=arch=amd64 --platform=linux/amd64 --name=my-app
gib build --target=tar://arm64.tar --parameter=arch=arm64 --platform=linux/arm64 --name=my-app
gib push amd64.tar arm64.tar my-registry.example.com/my-app:1.4.0
```

Jib lays the same layers on every platform it builds for, so an image
whose layers differ by platform, a Go program linked for each, is built
once per platform. Given tarballs or directories with one image each,
`gib push` reads each platform from its image config and publishes the
images in the order given. Docker images produce a Docker manifest list
and OCI images produce an OCI index. Mixing formats or repeating a
platform fails. The same images in the same order give the same digest.

The destination must name a tag. If an input holds several tagged images,
exactly one must match the destination repository.
Credentials resolve as for `gib build`.

### Minimal `jib.yaml`

```yaml
apiVersion: jib/v1alpha1
kind: BuildFile

from:
  image: ubuntu

entrypoint: ["/app/run.sh"]

layers:
  entries:
    - name: app
      files:
        - src: .
          dest: /app
```

### Beyond Jib: `extract` and `preserve`

Two keys of a copy are gib's, not Jib's; a build file that uses either
is not read by Jib. Without them a copy is Jib's, byte for byte.

```yaml
layers:
  entries:
    - name: dependencies
      files:
        - src: dist-app/node_modules
          dest: /app/node_modules
          preserve: true
    - name: app
      files:
        - src: dist/bundle.tar.gz
          dest: /app
          extract: true
```

- `extract: true` unpacks the tar archive `src` names, gzipped or not as
  its bytes say, at `dest`, as Docker's `ADD` unpacks a local archive.
  Each entry takes the copy's properties, as a file a copy walks does:
  the archive's own modes, owners and times are not kept, except that a
  file that may be run is 0755, and a symbolic link stays the link it is. The archive's root (`./`) is `dest` itself. Refused, by the
  entry's name: an entry that leaves `dest` (absolute, or through `..`);
  a hard link, device or FIFO; a whiteout (`.wh.*`, anywhere in its
  path); a path the archive names twice; an entry beneath a link or a
  file it holds; an archive of nothing; and one whose files hold more
  than 4 GiB unpacked, which is held in memory until its layer is
  written. `src` must be a file, and `includes` and `excludes` do not
  apply.
- `preserve: true` copies a directory as Docker's `COPY` does: a symbolic
  link beneath `src` is kept as the link it is, its target as written,
  where Jib follows it (a link to a directory becoming an empty one, a
  link to a file its content, a link to nothing refused). A file that may
  be run is 0755; any other takes the copy's `filePermissions`. A `src`
  that is itself a symbolic link is refused.

A layer that holds a symbolic link and any other entry at its path or
beneath it is refused.

### Pull a base image into a tarball

```sh
gib pull --platform linux/arm64 -- alpine@sha256:<digest> base.tar
```

`pull` writes what `crane pull --platform <platform> -- <image>
<tarball>` writes, byte for byte: a docker-save tarball of the image, or
of an index the image for `--platform` (`linux/amd64` where it is not
given). The tarball names the image as it was written, whichever registry
its bytes came from, so `gib build --from tar://base.tar` makes the same
image of it wherever it was pulled.

### Registry mirrors

`gib build` and `gib pull` pull a base image through the mirrors
`registries.conf` names, as Podman, Buildah and skopeo pull it
([containers-registries.conf(5)](https://github.com/containers/image/blob/main/docs/containers-registries.conf.5.md)),
read by containers/image's own reader: the file
`CONTAINERS_REGISTRIES_CONF` names, else the user's
(`$XDG_CONFIG_HOME/containers/registries.conf` or
`~/.config/containers/registries.conf`), else
`/etc/containers/registries.conf`, with their `registries.conf.d`
drop-ins.

```toml
[[registry]]
location = "docker.io"
[[registry.mirror]]
location = "mirror.example.com/dockerhub"
```

Each mirror of the image's registry is tried in order, then the registry
at its `location`; a registry that says `blocked` is refused, before any
mirror, and a mirror or location it blocks is passed over. A place
registries.conf names is reached over TLS unless it says `insecure`.
`mirror-by-digest-only`, `pull-from-mirror`, `insecure` and
`namespace-proxy` are read as containers/image reads them. An image named
by its digest is held to that digest wherever it comes from. A name with
no registry is Docker Hub's, as Docker and Jib read it:
`unqualified-search-registries` and short-name aliases are not read, so a
name always means one image. A mirror is asked without credentials by
`gib build`, as Jib asks its mirrors, and with those of the default
keychain by `gib pull`, as crane asks; the credentials given for a base
image are sent to its registry alone, never to a `location` that stands
in for it. Once a place has answered the image's manifest, its layers are
pulled from that place too; `gib pull` takes an image named by its digest
from the next place where one fails to give the rest of it.

## CLI Reference

```
gib build --target <image> [options] [@<argfile>...]
```

`gib build` takes the options of `jib build`, and refuses what it
refuses: a command line Jib rejects exits 2, a build that fails exits
1. The container settings of `jib jar` and `jib war` (`--entrypoint`
and the like) belong in the build file. Two options are gib's own:
`--from` builds on another base image than the build file names, such
as a tarball a sandboxed build is handed in place of a registry pull,
and `--platform` builds for one platform in place of the build file's,
for an image built once per platform.

| Option | Description |
|---|---|
| `-t, --target` | **(required)** Target image: a reference, `registry://<ref>`, `docker://<ref>`, `tar://<path>` or `oci://<directory>` |
| `--name` | Image name (required with `tar://`, optional with `oci://`, which defaults to an unnamed `latest` tag) |
| `--from` | The base image, in place of the build file's `from.image` (gib only) |
| `--platform` | The one platform, `os/arch`, to build for, in place of the build file's `from.platforms` (gib only) |
| `-b, --build-file` | Build file path (default: `<context>/jib.yaml`) |
| `-c, --context` | Build context directory (default: `.`) |
| `-p, --parameter` | Template parameter `name=value` (repeatable) |
| `--additional-tags` | Extra tags, comma separated (repeatable) |
| `--credential-helper` | A credential helper: its path, or the suffix of `docker-credential-<suffix>` |
| `--username / --password` | Credentials for both registries; `--password` alone prompts for it |
| `--to-*`, `--from-*` | The same, for the target or the base image registry alone |
| `--allow-insecure-registries` | Reach a registry without TLS verification, then over HTTP |
| `--send-credentials-over-http` | Send credentials over plain HTTP |
| `--image-metadata-out` | Write the image's digest, ID and tags to a JSON file |
| `--verbosity` | `quiet`, `error`, `warn`, `lifecycle` (default), `info` or `debug` |
| `--console` | `auto` (default), `rich` or `plain` |

Without credentials given, they are found where Jib finds them: Podman's
`auth.json`, Docker's `config.json` (its credential helpers too),
`docker-credential-gcr` for `gcr.io` and `docker-credential-ecr-login`
for `amazonaws.com`, and Google's Application Default Credentials.
Registry mirrors are read from Jib's global `config.json`, and then from
`registries.conf` (see [Registry mirrors](#registry-mirrors)).

Run `gib build --help` for the full list of options.

```
gib push <tarball-or-directory>... <reference> [options]
```

| Option | Description |
|---|---|
| `--to-username / --to-password` | Target registry credentials |
| `--to-credential-helper` | Target registry credential helper |
| `--username / --password`, `--credential-helper` | Fallbacks for the above |
| `--allow-insecure-registries` | Reach a registry without TLS verification, then over HTTP |

## Go Library

Use Gib programmatically to build container images in your Go applications:

```go
builder := gib.From("ubuntu:22.04").
    SetEntrypoint("sh", "run.sh").
    SetUser("appuser").
    SetWorkingDirectory("/app")

result, err := builder.Containerize(
    context.Background(),
    gib.ToRegistry("my-registry.example.com/app:v1"),
)
```

For a directory, use `gib.ToOCI("out", gib.WithImageName("app:1"))` as
the target. Use `gib.FromImage(gib.OCISource("out"))` to build on it.
`Containerizer.Push` and `PushIndex` accept directory and tarball paths.

Or build from an existing `jib.yaml`:

```go
spec, _ := buildfile.Parse("jib.yaml", nil)
builder, _ := buildfile.Convert(spec, ".", nil)
result, _ := builder.Containerize(ctx, gib.ToTar("image.tar", gib.WithTarImageName("app")))
```

## License

[Apache 2.0](LICENSE)
