//go:build !windows

package main

import "os"

func registrySyncV2ReadSecurity(*os.File) (string, error) { return "", nil }

func registrySyncV2CreatePrivateStage(parent string) (*os.File, error) {
	return os.CreateTemp(parent, ".registry-v2-owned-*")
}

func registrySyncV2PrivateStage(f *os.File) bool {
	info, err := f.Stat()
	return err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0077 == 0
}

func registrySyncV2FinalizeStageSecurity(*os.File, string) (string, error) { return "", nil }

func registrySyncV2StageModeMatches(actual, expected os.FileMode) bool {
	return actual.Perm() == expected.Perm()
}
