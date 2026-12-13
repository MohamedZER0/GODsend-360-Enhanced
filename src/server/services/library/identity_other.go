//go:build !unix

package library

import "io/fs"

// A missing identity disables cache reuse and move matching.
func fileIdentity(info fs.FileInfo) string { return "" }

// Link counts are not exposed by portable os.FileInfo.
func singleLink(fs.FileInfo) bool { return true }
