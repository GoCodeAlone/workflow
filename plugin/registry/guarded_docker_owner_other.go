//go:build !linux && !darwin

package registry

import "os"

// Other platforms require a separately qualified private config ACL contract.
const guardedDockerPrivateSupported = false

func guardedDockerOwner(os.FileInfo, bool) bool { return false }

func guardedDockerOpenConfig(*os.Root) (*os.File, error) { return nil, os.ErrInvalid }
