package buildfile

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jbadeau/gib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These hold gib's two keys of a copy that Jib has not: extract, which
// unpacks an archive at the copy's dest as Docker's ADD does, and
// preserve, which copies a directory as Docker's COPY does. Without
// either a copy is Jib's, which TestJibCompat holds.

// member is an entry of an archive a test writes.
type member struct {
	name     string
	typeflag byte
	mode     int64
	body     string
	link     string
	uid      int
	mtime    time.Time
}

// archive writes members as a tar, gzipped where zipped, into dir.
func archive(t *testing.T, dir, name string, zipped bool, members ...member) string {
	t.Helper()
	var raw bytes.Buffer
	tw := tar.NewWriter(&raw)
	for _, m := range members {
		h := &tar.Header{Name: m.name, Typeflag: m.typeflag, Mode: m.mode, Linkname: m.link, Uid: m.uid, ModTime: m.mtime, Format: tar.FormatPAX}
		if m.typeflag == tar.TypeReg {
			h.Size = int64(len(m.body))
		}
		require.NoError(t, tw.WriteHeader(h))
		if m.typeflag == tar.TypeReg {
			_, err := tw.Write([]byte(m.body))
			require.NoError(t, err)
		}
	}
	require.NoError(t, tw.Close())
	out := raw.Bytes()
	if zipped {
		var z bytes.Buffer
		zw := gzip.NewWriter(&z)
		_, err := zw.Write(out)
		require.NoError(t, err)
		require.NoError(t, zw.Close())
		out = z.Bytes()
	}
	p := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(p, out, 0o644))
	return p
}

// bundle is an archive as Backstage's CLI writes one: its root "./" of
// a temporary directory's mode, its files beneath it, an executable and
// a link among them.
func bundle(t *testing.T, dir string, zipped bool) string {
	t.Helper()
	return archive(t, dir, "bundle.tar.gz", zipped,
		member{name: "./", typeflag: tar.TypeDir, mode: 0o700},
		member{name: "package.json", typeflag: tar.TypeReg, mode: 0o644, body: "{}"},
		member{name: "packages/backend/dist/index.cjs.js", typeflag: tar.TypeReg, mode: 0o644, body: "main"},
		member{name: "packages/backend/bin/run", typeflag: tar.TypeReg, mode: 0o755, body: "run"},
		member{name: "packages/backend/current", typeflag: tar.TypeSymlink, link: "dist"},
	)
}

// built is a layer of what a build file's layers hold, by name: each
// entry's header, and each file's content.
type built struct {
	headers  map[string]*tar.Header
	contents map[string]string
}

// layerOf builds every layer the build file in dir says into one layer,
// as gib builds one.
func layerOf(t *testing.T, dir, file string) (built, error) {
	t.Helper()
	path := filepath.Join(dir, "jib.yaml")
	require.NoError(t, os.WriteFile(path, []byte(head+file), 0o644))
	spec, err := Parse(path, nil)
	if err != nil {
		return built{}, err
	}
	all := gib.FileEntriesLayer{Name: "all"}
	for _, entry := range spec.Layers.Entries {
		props := defaultProperties()
		if entry.Properties != nil {
			if props, err = mergeProperties(props, entry.Properties); err != nil {
				return built{}, err
			}
		}
		l, err := buildLayer(entry, props, dir)
		if err != nil {
			return built{}, err
		}
		all.Entries = append(all.Entries, l.Entries...)
	}
	raw, err := all.Tar()
	if err != nil {
		return built{}, err
	}
	b := built{headers: map[string]*tar.Header{}, contents: map[string]string{}}
	r := tar.NewReader(bytes.NewReader(raw))
	for {
		h, err := r.Next()
		if err == io.EOF {
			return b, nil
		}
		require.NoError(t, err)
		b.headers[h.Name] = h
		body, err := io.ReadAll(r)
		require.NoError(t, err)
		b.contents[h.Name] = string(body)
	}
}

const head = "apiVersion: jib/v1alpha1\nkind: BuildFile\n"

func TestAnArchiveIsUnpackedAtItsDest(t *testing.T) {
	for _, zipped := range []bool{true, false} {
		dir := t.TempDir()
		bundle(t, dir, zipped)
		b, err := layerOf(t, dir, "layers: {entries: [{name: app, files: [{src: bundle.tar.gz, dest: /app, extract: true}]}]}\n")
		require.NoError(t, err)

		require.Contains(t, b.headers, "app/")
		assert.Equal(t, int64(0o40755), b.headers["app/"].Mode, "the archive's root is the dest, with the copy's directory permissions and not the archive's 0700")
		assert.Equal(t, "{}", b.contents["app/package.json"])
		assert.Equal(t, "main", b.contents["app/packages/backend/dist/index.cjs.js"])
		assert.Equal(t, int64(0o100644), b.headers["app/package.json"].Mode)
		assert.Equal(t, int64(0o100755), b.headers["app/packages/backend/bin/run"].Mode, "an executable stays executable")
		require.Contains(t, b.headers, "app/packages/backend/current")
		assert.Equal(t, byte(tar.TypeSymlink), b.headers["app/packages/backend/current"].Typeflag)
		assert.Equal(t, "dist", b.headers["app/packages/backend/current"].Linkname)
		assert.Equal(t, int64(0o40755), b.headers["app/packages/"].Mode, "a directory the archive implies takes the copy's directory permissions")
	}
}

func TestAnArchiveCopiedWithoutExtractIsTheFileItIs(t *testing.T) {
	dir := t.TempDir()
	bundle(t, dir, true)
	b, err := layerOf(t, dir, "layers: {entries: [{name: app, files: [{src: bundle.tar.gz, dest: /app/bundle.tar.gz}]}]}\n")
	require.NoError(t, err)
	require.Contains(t, b.headers, "app/bundle.tar.gz")
	assert.Equal(t, byte(tar.TypeReg), b.headers["app/bundle.tar.gz"].Typeflag)
	assert.NotContains(t, b.headers, "app/package.json")
}

func TestAnArchivesEntriesTakeTheCopysProperties(t *testing.T) {
	dir := t.TempDir()
	at := time.Unix(1_700_000_000, 0)
	archive(t, dir, "a.tar", false,
		member{name: "f", typeflag: tar.TypeReg, mode: 0o664, body: "x", uid: 0, mtime: at},
		member{name: "d/", typeflag: tar.TypeDir, mode: 0o700, uid: 0, mtime: at})
	archive(t, dir, "b.tar", false,
		member{name: "f", typeflag: tar.TypeReg, mode: 0o600, body: "x", uid: 1000, mtime: at.Add(time.Hour)},
		member{name: "d/", typeflag: tar.TypeDir, mode: 0o750, uid: 1000, mtime: at.Add(time.Hour)})
	archive(t, dir, "c.tar", false,
		member{name: "f", typeflag: tar.TypeReg, mode: 0o664, body: "y"},
		member{name: "d/", typeflag: tar.TypeDir, mode: 0o700})

	props := "properties: {user: '65532', group: '65532', filePermissions: '640', directoryPermissions: '750', timestamp: '5000'}"
	of := func(src string) built {
		b, err := layerOf(t, dir, "layers: {entries: [{name: app, files: [{src: "+src+", dest: /app, extract: true, "+props+"}]}]}\n")
		require.NoError(t, err)
		return b
	}
	a := of("a.tar")
	f := a.headers["app/f"]
	assert.Equal(t, 65532, f.Uid)
	assert.Equal(t, 65532, f.Gid)
	assert.Equal(t, int64(0o100640), f.Mode)
	assert.Equal(t, time.UnixMilli(5000).UTC(), f.ModTime.UTC())
	assert.Equal(t, int64(0o40750), a.headers["app/d/"].Mode)
	assert.Equal(t, 65532, a.headers["app/d/"].Uid)
	assert.Equal(t, 65532, a.headers["app/"].Uid, "the dest the archive's entries imply is the copy's too")

	assert.Equal(t, a.headers, of("b.tar").headers, "archives that differ only in their modes, owners and times are one layer")
	assert.NotEqual(t, a.contents, of("c.tar").contents, "an archive of other content is another layer")
}

func TestAnArchiveEntryThatLeavesItsDestIsRefused(t *testing.T) {
	for name, entry := range map[string]member{
		"above":    {name: "../x", typeflag: tar.TypeReg, body: "x"},
		"absolute": {name: "/x", typeflag: tar.TypeReg, body: "x"},
		"through":  {name: "a/../../x", typeflag: tar.TypeReg, body: "x"},
	} {
		dir := t.TempDir()
		archive(t, dir, "a.tar", false, entry)
		_, err := layerOf(t, dir, "layers: {entries: [{name: app, files: [{src: a.tar, dest: /app, extract: true}]}]}\n")
		require.ErrorContains(t, err, "leaves", name)
		require.ErrorContains(t, err, entry.name, name)
	}
	dir := t.TempDir()
	archive(t, dir, "a.tar", false, member{name: "a/../b", typeflag: tar.TypeReg, body: "x"})
	b, err := layerOf(t, dir, "layers: {entries: [{name: app, files: [{src: a.tar, dest: /app, extract: true}]}]}\n")
	require.NoError(t, err, "a name that stays within the dest is taken")
	assert.Equal(t, "x", b.contents["app/b"])
}

func TestAnArchiveOfWhatIsNoFileDirectoryOrLinkIsRefused(t *testing.T) {
	for name, entry := range map[string]member{
		"hard link": {name: "h", typeflag: tar.TypeLink, link: "f"},
		"device":    {name: "c", typeflag: tar.TypeChar},
		"fifo":      {name: "p", typeflag: tar.TypeFifo},
		"whiteout":  {name: "d/.wh.f", typeflag: tar.TypeReg, body: ""},
	} {
		dir := t.TempDir()
		archive(t, dir, "a.tar", false, member{name: "f", typeflag: tar.TypeReg, body: "x"}, entry)
		_, err := layerOf(t, dir, "layers: {entries: [{name: app, files: [{src: a.tar, dest: /app, extract: true}]}]}\n")
		require.ErrorContains(t, err, entry.name, name)
	}
}

func TestAnArchiveThatSaysOnePathTwiceIsRefused(t *testing.T) {
	for name, c := range map[string]struct {
		members []member
		why     string
	}{
		"two files":            {[]member{{name: "f", typeflag: tar.TypeReg, body: "a"}, {name: "./f", typeflag: tar.TypeReg, body: "b"}}, "twice"},
		"a file and directory": {[]member{{name: "f", typeflag: tar.TypeReg, body: "a"}, {name: "f/", typeflag: tar.TypeDir}}, "twice"},
		"beneath a link":       {[]member{{name: "l", typeflag: tar.TypeSymlink, link: "d"}, {name: "l/f", typeflag: tar.TypeReg, body: "a"}}, "beneath a symbolic link"},
	} {
		dir := t.TempDir()
		archive(t, dir, "a.tar", false, c.members...)
		_, err := layerOf(t, dir, "layers: {entries: [{name: app, files: [{src: a.tar, dest: /app, extract: true}]}]}\n")
		require.ErrorContains(t, err, c.why, name)
	}
	dir := t.TempDir()
	archive(t, dir, "a.tar", false, member{name: "l", typeflag: tar.TypeSymlink, link: "d"}, member{name: "d/f", typeflag: tar.TypeReg, body: "a"})
	_, err := layerOf(t, dir, "layers: {entries: [{name: app, files: [{src: a.tar, dest: /app, extract: true}]}]}\n")
	require.NoError(t, err, "a link beside what it leads to, the control, builds")
}

func TestAnArchiveCopyIsOfOneArchiveAndNothingElse(t *testing.T) {
	dir := t.TempDir()
	bundle(t, dir, true)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "static"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "static", "f"), []byte("f"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "plain.txt"), []byte("no tar at all, but long enough to be read as one, more than five hundred and twelve bytes would be needed for a header, which this is not"), 0o644))

	_, err := layerOf(t, dir, "layers: {entries: [{name: app, files: [{src: bundle.tar.gz, dest: /app, extract: true, includes: ['**']}]}]}\n")
	require.ErrorContains(t, err, "includes/excludes")
	_, err = layerOf(t, dir, "layers: {entries: [{name: app, files: [{src: static, dest: /app, extract: true}]}]}\n")
	require.ErrorContains(t, err, "static")
	_, err = layerOf(t, dir, "layers: {entries: [{name: app, files: [{src: plain.txt, dest: /app, extract: true}]}]}\n")
	require.ErrorContains(t, err, "plain.txt")
	_, err = layerOf(t, dir, "layers: {entries: [{name: app, files: [{src: static, dest: /app, includes: ['**']}]}]}\n")
	require.NoError(t, err, "a directory copy with includes, the control, builds")
}

func TestExtractAndPreserveAreBooleans(t *testing.T) {
	dir := t.TempDir()
	bundle(t, dir, true)
	_, err := layerOf(t, dir, "layers: {entries: [{name: app, files: [{src: bundle.tar.gz, dest: /app, extract: 'yes'}]}]}\n")
	require.ErrorContains(t, err, "extract")
	_, err = layerOf(t, dir, "layers: {entries: [{name: app, files: [{src: bundle.tar.gz, dest: /app, preserve: 1}]}]}\n")
	require.ErrorContains(t, err, "preserve")
	_, err = layerOf(t, dir, "layers: {entries: [{name: app, files: [{src: bundle.tar.gz, dest: /app/b, extract: false, preserve: false}]}]}\n")
	require.NoError(t, err)
}

// linked lays out a directory as Yarn's node-modules linker leaves one
// that is handed alone: a link to a workspace that is not there, a link
// to a directory that is, a launcher's link to a file and an executable.
func linked(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	nm := filepath.Join(dir, "app", "node_modules")
	require.NoError(t, os.MkdirAll(filepath.Join(nm, "@internal"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(nm, "dep", "bin"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(nm, ".bin"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "app", "plugins", "there"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(nm, "dep", "bin", "cli.js"), []byte("cli"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(nm, "dep", "index.js"), []byte("dep"), 0o644))
	require.NoError(t, os.Symlink("../../plugins/gone", filepath.Join(nm, "@internal", "gone")))
	require.NoError(t, os.Symlink("../../plugins/there", filepath.Join(nm, "@internal", "there")))
	require.NoError(t, os.Symlink("../dep/bin/cli.js", filepath.Join(nm, ".bin", "cli")))
	return dir
}

func TestAPreservedCopyKeepsLinksAndExecutables(t *testing.T) {
	dir := linked(t)
	b, err := layerOf(t, dir, "layers: {entries: [{name: deps, files: [{src: app, dest: /app, preserve: true}]}]}\n")
	require.NoError(t, err)
	for at, to := range map[string]string{
		"app/node_modules/@internal/gone":  "../../plugins/gone",
		"app/node_modules/@internal/there": "../../plugins/there",
		"app/node_modules/.bin/cli":        "../dep/bin/cli.js",
	} {
		require.Contains(t, b.headers, at)
		assert.Equal(t, byte(tar.TypeSymlink), b.headers[at].Typeflag, at)
		assert.Equal(t, to, b.headers[at].Linkname, at)
	}
	assert.Equal(t, int64(0o100755), b.headers["app/node_modules/dep/bin/cli.js"].Mode)
	assert.Equal(t, int64(0o100644), b.headers["app/node_modules/dep/index.js"].Mode)
}

func TestACopyThatDoesNotPreserveFollowsLinksAsJibDoes(t *testing.T) {
	dir := linked(t)
	require.NoError(t, os.Remove(filepath.Join(dir, "app", "node_modules", "@internal", "gone")))
	b, err := layerOf(t, dir, "layers: {entries: [{name: deps, files: [{src: app, dest: /app}]}]}\n")
	require.NoError(t, err)
	assert.Equal(t, byte(tar.TypeDir), b.headers["app/node_modules/@internal/there/"].Typeflag, "a link to a directory is the empty directory Jib makes of it")
	assert.Equal(t, byte(tar.TypeReg), b.headers["app/node_modules/.bin/cli"].Typeflag, "a link to a file is the file's content")
	assert.Equal(t, "cli", b.contents["app/node_modules/.bin/cli"])
	assert.Equal(t, int64(0o100644), b.headers["app/node_modules/dep/bin/cli.js"].Mode, "every file takes the copy's permissions")

	_, err = layerOf(t, linked(t), "layers: {entries: [{name: deps, files: [{src: app, dest: /app}]}]}\n")
	require.Error(t, err, "a link to nothing is refused, as before")
}

func TestALinkAndWhatIsBeneathItInOneLayerAreRefused(t *testing.T) {
	dir := linked(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "f"), []byte("f"), 0o644))
	_, err := layerOf(t, dir, "layers: {entries: [{name: deps, files: [{src: app, dest: /app, preserve: true}, {src: f, dest: /app/node_modules/@internal/gone/f}]}]}\n")
	require.ErrorContains(t, err, "app/node_modules/@internal/gone")
	_, err = layerOf(t, dir, "layers: {entries: [{name: deps, files: [{src: app, dest: /app, preserve: true}, {src: f, dest: /app/node_modules/f}]}]}\n")
	require.NoError(t, err, "a file beside the link, the control, builds")
}

func TestAWhiteoutAnywhereInAnArchiveEntrysPathIsRefused(t *testing.T) {
	dir := t.TempDir()
	archive(t, dir, "a.tar", false, member{name: "d/.wh.x/f", typeflag: tar.TypeReg, body: "x"})
	_, err := layerOf(t, dir, "layers: {entries: [{name: app, files: [{src: a.tar, dest: /app, extract: true}]}]}\n")
	require.ErrorContains(t, err, "whiteout")
	dir = t.TempDir()
	archive(t, dir, "a.tar", false, member{name: "d/wh.x/f", typeflag: tar.TypeReg, body: "x"})
	_, err = layerOf(t, dir, "layers: {entries: [{name: app, files: [{src: a.tar, dest: /app, extract: true}]}]}\n")
	require.NoError(t, err, "a name that only resembles one, the control, is taken")
}

func TestAnArchiveEntryBeneathAFileItHoldsIsRefused(t *testing.T) {
	dir := t.TempDir()
	archive(t, dir, "a.tar", false, member{name: "f", typeflag: tar.TypeReg, body: "x"}, member{name: "f/g", typeflag: tar.TypeReg, body: "y"})
	_, err := layerOf(t, dir, "layers: {entries: [{name: app, files: [{src: a.tar, dest: /app, extract: true}]}]}\n")
	require.ErrorContains(t, err, "beneath a file")
}

func TestALinkAndAnotherEntryOfItsNameInOneLayerAreRefused(t *testing.T) {
	dir := linked(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "f"), []byte("f"), 0o644))
	_, err := layerOf(t, dir, "layers: {entries: [{name: deps, files: [{src: f, dest: /app/node_modules/@internal/gone}, {src: app, dest: /app, preserve: true}]}]}\n")
	require.ErrorContains(t, err, "app/node_modules/@internal/gone")
}

func TestAnArchiveTooLargeToUnpackIsRefused(t *testing.T) {
	defer func(was int64) { unpackedLimit = was }(unpackedLimit)
	unpackedLimit = 3
	dir := t.TempDir()
	archive(t, dir, "a.tar", false, member{name: "f", typeflag: tar.TypeReg, body: "four"})
	_, err := layerOf(t, dir, "layers: {entries: [{name: app, files: [{src: a.tar, dest: /app, extract: true}]}]}\n")
	require.ErrorContains(t, err, "more than")
	unpackedLimit = 4
	_, err = layerOf(t, dir, "layers: {entries: [{name: app, files: [{src: a.tar, dest: /app, extract: true}]}]}\n")
	require.NoError(t, err, "an archive within the limit, the control, is unpacked")
}

func TestARunnableFileOfAPreservedCopyIs0755(t *testing.T) {
	dir := linked(t)
	b, err := layerOf(t, dir, "layers: {entries: [{name: deps, properties: {filePermissions: '600'}, files: [{src: app, dest: /app, preserve: true}]}]}\n")
	require.NoError(t, err)
	assert.Equal(t, int64(0o100755), b.headers["app/node_modules/dep/bin/cli.js"].Mode)
	assert.Equal(t, int64(0o100600), b.headers["app/node_modules/dep/index.js"].Mode, "a file that is not runnable takes the copy's permissions")
}

func TestAPreservedCopyOfALinkIsRefused(t *testing.T) {
	dir := linked(t)
	require.NoError(t, os.Symlink("app", filepath.Join(dir, "through")))
	_, err := layerOf(t, dir, "layers: {entries: [{name: deps, files: [{src: through, dest: /app, preserve: true}]}]}\n")
	require.ErrorContains(t, err, "symbolic link")
}
