package scraper

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/network"
)

// ErrNoSavedSession is returned when the configured AUTH_FILE does not exist or has no cookies.
var ErrNoSavedSession = errors.New("no saved session cookies found")

// saveCookies writes browser cookies as JSON to authFile, creating parent
// directories if needed and enforcing 0600 file permissions.
func saveCookies(authFile string, cookies []*network.Cookie) error {
	if authFile == "" {
		return errors.New("auth file path is empty")
	}

	dir := filepath.Dir(authFile)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create auth directory %s: %w", dir, err)
	}

	data, err := json.MarshalIndent(cookies, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal cookies: %w", err)
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(dir, ".auth-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp auth file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp auth file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp auth file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp auth file: %w", err)
	}

	if err := os.Rename(tmpPath, authFile); err != nil {
		return fmt.Errorf("replace auth file %s: %w", authFile, err)
	}
	cleanup = false

	// Explicitly ensure 0600 permissions on the final file.
	if err := os.Chmod(authFile, 0o600); err != nil {
		return fmt.Errorf("chmod auth file %s: %w", authFile, err)
	}
	return nil
}

// loadCookies reads previously saved cookies from authFile.
func loadCookies(authFile string) ([]*network.Cookie, error) {
	if authFile == "" {
		return nil, errors.New("auth file path is empty")
	}

	data, err := os.ReadFile(authFile)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s", ErrNoSavedSession, authFile)
		}
		return nil, fmt.Errorf("read auth file %s: %w", authFile, err)
	}

	var cookies []*network.Cookie
	if err := json.Unmarshal(data, &cookies); err != nil {
		return nil, fmt.Errorf("parse auth file %s: %w", authFile, err)
	}
	if len(cookies) == 0 {
		return nil, fmt.Errorf("%w: %s is empty", ErrNoSavedSession, authFile)
	}
	return cookies, nil
}

// cookiesToParams converts CDP network.Cookie entries into network.CookieParam
// values suitable for Storage.setCookies / Network.setCookies.
func cookiesToParams(cookies []*network.Cookie) []*network.CookieParam {
	params := make([]*network.CookieParam, 0, len(cookies))
	for _, c := range cookies {
		if c == nil || c.Name == "" {
			continue
		}
		p := &network.CookieParam{
			Name:         c.Name,
			Value:        c.Value,
			Domain:       c.Domain,
			Path:         c.Path,
			Secure:       c.Secure,
			HTTPOnly:     c.HTTPOnly,
			SameSite:     c.SameSite,
			Priority:     c.Priority,
			SourceScheme: c.SourceScheme,
			SourcePort:   c.SourcePort,
			PartitionKey: c.PartitionKey,
		}
		if !c.Session && c.Expires > 0 {
			p.Expires = cdp.TimeSinceEpoch(c.Expires)
		}
		params = append(params, p)
	}
	return params
}
