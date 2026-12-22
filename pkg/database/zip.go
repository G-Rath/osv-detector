package database

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/tidwall/gjson"
	"golang.org/x/sync/errgroup"
)

type ZipDB struct {
	memDB

	name             string
	identifier       string
	ArchiveURL       string
	WorkingDirectory string
	Offline          bool
	UpdatedAt        string
}

func (db *ZipDB) Name() string       { return db.name }
func (db *ZipDB) Identifier() string { return db.identifier }

// Cache stores the OSV database archive for re-use
type Cache struct {
	URL  string `json:"url"`
	ETag string `json:"etag"`
	Date string `json:"date"`
	Body []byte `json:"body"`
}

var ErrOfflineDatabaseNotFound = errors.New("no offline version of the OSV database is available")
var ErrUnexpectedStatusCode = errors.New("db host returned an unexpected status code")

func (db *ZipDB) cachePath() string {
	hash := sha256.Sum256([]byte(db.ArchiveURL))
	fileName := fmt.Sprintf("osv-detector-%x-db.json", hash)

	return filepath.Join(os.TempDir(), fileName)
}

func (db *ZipDB) fetchZip() ([]byte, error) {
	var cache *Cache
	cachePath := db.cachePath()

	if cacheContent, err := os.ReadFile(cachePath); err == nil {
		err := json.Unmarshal(cacheContent, &cache)

		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "Failed to parse cache from %s: %v\n", cachePath, err)
		}
	}

	if db.Offline {
		if cache == nil {
			return nil, ErrOfflineDatabaseNotFound
		}

		db.UpdatedAt = cache.Date

		return cache.Body, nil
	}

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, db.ArchiveURL, nil)

	if err != nil {
		return nil, fmt.Errorf("could not retrieve OSV database archive: %w", err)
	}

	if cache != nil {
		req.Header.Add("If-None-Match", cache.ETag)
		req.Header.Add("If-Modified-Since", cache.Date)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("could not retrieve OSV database archive: %w", err)
	}

	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotModified {
		db.UpdatedAt = cache.Date

		return cache.Body, nil
	} else if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w (%s)", ErrUnexpectedStatusCode, resp.Status)
	}

	var body []byte

	body, err = io.ReadAll(resp.Body)

	if err != nil {
		return nil, fmt.Errorf("could not read OSV database archive from response: %w", err)
	}

	etag := resp.Header.Get("ETag")
	date := resp.Header.Get("Date")

	db.UpdatedAt = date

	if etag != "" || date != "" {
		cache = &Cache{ETag: etag, Date: date, Body: body, URL: db.ArchiveURL}
	}

	cacheContents, err := json.Marshal(cache)

	if err == nil {
		//nolint:gosec // being world readable is fine
		err = os.WriteFile(cachePath, cacheContents, 0644)

		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "Failed to write cache to %s: %v\n", cachePath, err)
		}
	}

	return body, nil
}

func mightAffectPackages(v OSV, names []string) bool {
	for _, affected := range v.Affected {
		if slices.Contains(names, affected.Package.NormalizedName()) {
			return true
		}
	}

	return false
}

// mightAffectPackagesBytes does the same check as mightAffectPackages, but without
// having to parse the whole advisory, since most will not affect any of the packages
func mightAffectPackagesBytes(content []byte, names []string) bool {
	for _, pkg := range gjson.GetBytes(content, "affected.#.package").Array() {
		p := Package{
			Name:      pkg.Get("name").String(),
			Ecosystem: Ecosystem(pkg.Get("ecosystem").String()),
		}

		if slices.Contains(names, p.NormalizedName()) {
			return true
		}
	}

	return false
}

// Loads the given zip file as an OSV, returning nil if it could not be loaded.
// It is assumed that the file is JSON and in the working directory of the db
func (db *ZipDB) loadZipFile(zipFile *zip.File, pkgNames []string, skipped *atomic.Int64) *OSV {
	file, err := zipFile.Open()
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "Could not read %s: %v\n", zipFile.Name, err)

		return nil
	}
	defer file.Close()

	content, err := io.ReadAll(file)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "Could not read %s: %v\n", zipFile.Name, err)

		return nil
	}

	if len(pkgNames) != 0 && !mightAffectPackagesBytes(content, pkgNames) {
		skipped.Add(1)

		return nil
	}

	var osv OSV

	if err := json.Unmarshal(content, &osv); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "%s is not a valid JSON file: %v\n", zipFile.Name, err)

		return nil
	}

	return &osv
}

// load fetches a zip archive of the OSV database and loads known vulnerabilities
// from it (which are assumed to be in json files following the OSV spec).
//
// Internally, the archive is cached along with the date that it was fetched
// so that a new version of the archive is only downloaded if it has been
// modified, per HTTP caching standards.
func (db *ZipDB) load(pkgNames []string) error {
	db.vulnerabilities = make(map[string][]OSV)

	body, err := db.fetchZip()

	if err != nil {
		return err
	}

	zipReader, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		return fmt.Errorf("could not read OSV database archive: %w", err)
	}

	results := make([]*OSV, len(zipReader.File))

	var skipped atomic.Int64
	var g errgroup.Group
	g.SetLimit(runtime.GOMAXPROCS(0))

	// Read all the files from the zip archive in parallel
	for i, zipFile := range zipReader.File {
		if !strings.HasPrefix(zipFile.Name, db.WorkingDirectory) {
			continue
		}

		if !strings.HasSuffix(zipFile.Name, ".json") {
			continue
		}

		g.Go(func() error {
			results[i] = db.loadZipFile(zipFile, pkgNames, &skipped)

			return nil
		})
	}

	_ = g.Wait()

	// add in archive order, as that determines which advisory is reported
	// when there are multiple that are aliases of each other
	for _, osv := range results {
		if osv != nil {
			// the workers have already filtered by package, so there's no need to do it again
			db.addVulnerability(*osv, nil)
		}
	}

	// the count includes advisories that don't affect any of the packages
	db.VulnerabilitiesCount += int(skipped.Load())

	return nil
}

func NewZippedDB(config Config, offline bool, pkgNames []string) (*ZipDB, error) {
	db := &ZipDB{
		name:             config.Name,
		identifier:       config.Identifier(),
		ArchiveURL:       config.URL,
		WorkingDirectory: config.WorkingDirectory,
		Offline:          offline,
	}
	if err := db.load(pkgNames); err != nil {
		return nil, fmt.Errorf("unable to fetch OSV database: %w", err)
	}

	return db, nil
}
