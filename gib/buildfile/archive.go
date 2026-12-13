package buildfile

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"sort"
	"strings"

	"github.com/jbadeau/gib"
)

// unpack is what a copy that extracts adds to its layer: each entry of
// the tar archive at src, gzipped or not as its bytes say, at its name
// beneath dest, as Docker's ADD unpacks a local archive. Each takes the
// copy's properties, as a file a copy walks does: the archive's own
// modes, owners and times are not kept, but that a file may be run is,
// and a symbolic link is kept as the link it is. The archive's root
// ("./") is dest itself, and every directory between dest and an entry
// is one of the copy's too. An entry that leaves dest, one of a path
// the archive names twice or beneath one of its links, a whiteout, and
// anything that is no file, directory or symbolic link are refused,
// each by the entry's name: unpacked, each would be read otherwise than
// it is written.
func unpack(src, dest string, props resolvedProperties) ([]gib.FileEntry, error) {
	f, err := os.Open(src)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	buffered := bufio.NewReader(f)
	var r io.Reader = buffered
	if magic, _ := buffered.Peek(2); bytes.Equal(magic, []byte{0x1f, 0x8b}) {
		z, err := gzip.NewReader(buffered)
		if err != nil {
			return nil, fmt.Errorf("%s is no gzipped tar archive: %w", src, err)
		}
		defer func() { _ = z.Close() }()
		r = z
	}
	refused := func(name, why string) error {
		return fmt.Errorf("the archive %s holds %q, %s", src, name, why)
	}
	at := func(rel string) string {
		if rel == "" {
			return dest
		}
		return path.Join(dest, rel)
	}
	entry := func(rel string) gib.FileEntry {
		return gib.FileEntry{DestinationPath: at(rel), ModificationTime: props.timestamp, Ownership: props.ownership()}
	}
	var entries []gib.FileEntry
	var unpacked int64
	kinds := map[string]byte{}
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("%s is no tar archive: %w", src, err)
		}
		if h.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		rel, ok := within(h.Name)
		if !ok {
			return nil, refused(h.Name, "which leaves the copy's dest")
		}
		for _, part := range strings.Split(rel, "/") {
			if strings.HasPrefix(part, ".wh.") {
				return nil, refused(h.Name, "a whiteout, which a layer reads as a deletion")
			}
		}
		if _, twice := kinds[rel]; twice {
			return nil, refused(h.Name, "a path the archive names twice")
		}
		e := entry(rel)
		switch h.Typeflag {
		case tar.TypeDir:
			e.Directory, e.Permissions = true, props.directoryPermissions
		case tar.TypeReg, '\x00':
			if rel == "" {
				return nil, refused(h.Name, "a file at the copy's dest")
			}
			if unpacked += h.Size; unpacked > unpackedLimit {
				return nil, fmt.Errorf("the archive %s holds more than %d bytes unpacked", src, unpackedLimit)
			}
			body, err := io.ReadAll(io.LimitReader(tr, h.Size))
			if err != nil {
				return nil, fmt.Errorf("reading %q of %s: %w", h.Name, src, err)
			}
			if body == nil {
				body = []byte{}
			}
			e.Contents, e.Permissions = body, executable(props.filePermissions, h.Mode)
		case tar.TypeSymlink:
			if rel == "" || h.Linkname == "" {
				return nil, refused(h.Name, "a link at the copy's dest, or to nothing named")
			}
			e.LinkTarget = h.Linkname
		default:
			return nil, refused(h.Name, "which is no file, directory or symbolic link")
		}
		kinds[rel] = h.Typeflag
		entries = append(entries, e)
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("the archive %s holds nothing", src)
	}
	for rel := range kinds {
		for above := path.Dir(rel); above != "."; above = path.Dir(above) {
			switch kind, there := kinds[above]; {
			case kind == tar.TypeSymlink:
				return nil, refused(rel, "beneath a symbolic link the archive holds")
			case there && kind != tar.TypeDir:
				return nil, refused(rel, "beneath a file the archive holds")
			}
			if _, there := kinds[above]; !there {
				d := entry(above)
				d.Directory, d.Permissions = true, props.directoryPermissions
				entries = append(entries, d)
				kinds[above] = tar.TypeDir
			}
		}
	}
	if _, there := kinds[""]; !there && dest != "/" {
		d := entry("")
		d.Directory, d.Permissions = true, props.directoryPermissions
		entries = append(entries, d)
	}
	// A directory before what it holds, so that the layer takes it as
	// the copy says and makes none of its own above an entry.
	sort.Slice(entries, func(i, j int) bool { return entries[i].DestinationPath < entries[j].DestinationPath })
	return entries, nil
}

// unpackedLimit is the most bytes the files of one archive may hold,
// unpacked: what is unpacked is held in memory until its layer is
// written, and an archive may say far more than it weighs.
var unpackedLimit int64 = 4 << 30

// within is a name of an archive as a path beneath where it is
// unpacked, "" for its root, and false where it leaves it.
func within(name string) (string, bool) {
	if strings.HasPrefix(name, "/") {
		return "", false
	}
	c := path.Clean(name)
	switch {
	case c == ".":
		return "", true
	case c == ".." || strings.HasPrefix(c, "../"):
		return "", false
	}
	return c, true
}

// executable is 0755 where mode says the file may be run, and perm
// otherwise: a copy that keeps whether a file runs.
func executable(perm fs.FileMode, mode int64) fs.FileMode {
	if mode&0o111 != 0 {
		return 0o755
	}
	return perm
}
