//go:build !unix

package bundle

import "os"

func openBundleFile(root *os.Root, name string) (*os.File, error) {
	return root.Open(name)
}
