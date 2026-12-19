//go:build !darwin && !linux

package client

import (
	"errors"
	"os"
)

func cardIdentity(*os.Root, *os.File) (string, error) {
	return "", errors.New("client: card source identity requires macOS or Linux")
}

func cardMetadataIssue(os.FileInfo, os.FileInfo) string { return "unsupported_identity" }
