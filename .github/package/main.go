// package zips a built plugin library the way the CLIProxyAPI installer expects:
// <id>_<version>_<goos>_<goarch>.zip with the library alone at the root, plus a
// sha256sum line beside it.
package main

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
)

func main() {
	if len(os.Args) != 6 {
		fmt.Fprintln(os.Stderr, "usage: package <dir> <id> <version> <goos> <goarch>")
		os.Exit(2)
	}
	dir, id, version, goos, goarch := os.Args[1], os.Args[2], os.Args[3], os.Args[4], os.Args[5]
	ext := map[string]string{"linux": "so", "darwin": "dylib", "windows": "dll"}[goos]
	if ext == "" {
		fail(fmt.Errorf("unsupported os %q", goos))
	}
	library := id + "." + ext
	data, err := os.ReadFile(filepath.Join(dir, library))
	fail(err)

	archive := fmt.Sprintf("%s_%s_%s_%s.zip", id, version, goos, goarch)
	out, err := os.Create(filepath.Join(dir, archive))
	fail(err)
	zw := zip.NewWriter(out)
	header := &zip.FileHeader{Name: library, Method: zip.Deflate}
	header.SetMode(0o755)
	entry, err := zw.CreateHeader(header)
	fail(err)
	_, err = entry.Write(data)
	fail(err)
	fail(zw.Close())
	fail(out.Close())

	zipped, err := os.ReadFile(filepath.Join(dir, archive))
	fail(err)
	sum := sha256.Sum256(zipped)
	line := hex.EncodeToString(sum[:]) + "  " + archive + "\n"
	fail(os.WriteFile(filepath.Join(dir, archive+".sha256"), []byte(line), 0o644))
	fmt.Print(line)
}

func fail(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
