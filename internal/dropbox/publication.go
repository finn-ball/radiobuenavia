package dropbox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sync"
	"time"
)

// Publication stages an output and then copies it to the archive. Retry calls
// on the same publication share the expected content hash.
type Publication struct {
	client      *Client
	localPath   string
	stagingPath string
	archivePath string
	contentHash func() (string, error)
}

func (c *Client) PreparePublication(localPath, name, stagingDir, archiveDir string) Publication {
	return Publication{
		client:      c,
		localPath:   localPath,
		stagingPath: remotePath(stagingDir, name),
		archivePath: remotePath(archiveDir, name),
		contentHash: sync.OnceValues(func() (string, error) {
			return fileContentHash(localPath)
		}),
	}
}

func (p Publication) Stage(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	err := p.client.WithContext(ctx).uploadFile(p.localPath, p.stagingPath)
	// Cancellation can race with a successful Dropbox commit. Check the staged
	// file without restarting the upload or waiting indefinitely.
	if ctx.Err() != nil && mayHaveWritten(err) {
		checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		return p.reconcile(checkCtx, p.stagingPath, err)
	}
	return p.reconcile(ctx, p.stagingPath, err)
}

func (p Publication) Archive(ctx context.Context) error {
	payload, err := json.Marshal(map[string]string{
		"from_path": p.stagingPath,
		"to_path":   p.archivePath,
	})
	if err != nil {
		return err
	}
	_, err = p.client.WithContext(ctx).doAPIRequest("/2/files/copy_v2", payload)
	return p.reconcile(ctx, p.archivePath, err)
}

func (p Publication) reconcile(ctx context.Context, path string, writeErr error) error {
	if !mayHaveWritten(writeErr) {
		return writeErr
	}
	remoteHash, found, err := p.client.WithContext(ctx).lookupContentHash(path)
	if err != nil {
		return fmt.Errorf("verify Dropbox destination %q after %v: %w", path, writeErr, err)
	}
	if !found {
		return writeErr
	}
	expected, err := p.contentHash()
	if err != nil {
		return fmt.Errorf("hash local export %q: %w", p.localPath, err)
	}
	if remoteHash != expected {
		return fmt.Errorf("destination %q in Dropbox contains different audio", path)
	}
	return nil
}

func mayHaveWritten(err error) bool {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode == http.StatusConflict || apiErr.StatusCode >= http.StatusInternalServerError
	}
	var requestErr *url.Error
	return errors.As(err, &requestErr) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF)
}

func (c *Client) lookupContentHash(path string) (string, bool, error) {
	payload, err := json.Marshal(map[string]string{"path": path})
	if err != nil {
		return "", false, err
	}
	resp, err := c.doAPIRequest("/2/files/get_metadata", payload)
	if err != nil {
		if isMissingPath(err) {
			return "", false, nil
		}
		return "", false, err
	}
	var metadata struct {
		Tag         string `json:".tag"`
		ContentHash string `json:"content_hash"`
	}
	if err := json.Unmarshal(resp, &metadata); err != nil {
		return "", false, err
	}
	if metadata.Tag != "file" || metadata.ContentHash == "" {
		return "", false, fmt.Errorf("path %q in Dropbox has no verifiable file content hash", path)
	}
	return metadata.ContentHash, true, nil
}

func isMissingPath(err error) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusConflict {
		return false
	}
	var payload struct {
		Error struct {
			Tag  string `json:".tag"`
			Path struct {
				Tag string `json:".tag"`
			} `json:"path"`
		} `json:"error"`
	}
	return json.Unmarshal([]byte(apiErr.Body), &payload) == nil &&
		payload.Error.Tag == "path" && payload.Error.Path.Tag == "not_found"
}

// Dropbox hashes each 4 MiB block, then hashes the concatenated binary digests.
func fileContentHash(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	hash := sha256.New()
	const contentHashBlockSize = 4 * 1024 * 1024
	block := make([]byte, contentHashBlockSize)
	for {
		n, err := io.ReadFull(file, block)
		if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
			return "", err
		}
		if n > 0 {
			digest := sha256.Sum256(block[:n])
			_, _ = hash.Write(digest[:])
		}
		if err != nil {
			return hex.EncodeToString(hash.Sum(nil)), nil
		}
	}
}
