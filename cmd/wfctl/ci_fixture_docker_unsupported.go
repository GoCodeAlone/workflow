//go:build !linux && !darwin

package main

import (
	"context"
	"errors"
)

func openCIFixtures(context.Context) (ciFixtureClient, error) {
	return nil, errors.New("CI dependencies require a pinned local Docker client on Linux or macOS")
}
