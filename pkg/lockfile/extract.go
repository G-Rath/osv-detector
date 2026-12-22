package lockfile

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	cpb "github.com/google/osv-scalibr/binary/proto/config_go_proto"
	"github.com/google/osv-scalibr/converter"
	"github.com/google/osv-scalibr/extractor"
	"github.com/google/osv-scalibr/extractor/filesystem"
	scalibrfs "github.com/google/osv-scalibr/fs"
)

func extract(
	localPath string,
	newExtractor func(*cpb.PluginConfig) (filesystem.Extractor, error),
	ecosystem Ecosystem,
) ([]PackageDetails, error) {
	ext, err := newExtractor(&cpb.PluginConfig{})
	if err != nil {
		return nil, fmt.Errorf("could not create extractor: %w", err)
	}

	info, err := os.Stat(localPath)
	if err != nil {
		return nil, fmt.Errorf("%w", err)
	}

	invs, err := extractWithExtractor(context.Background(), localPath, info, ext)

	// extractors can return valid packages alongside an error
	return invToPackageDetails(invs, ecosystem), err
}

func extractWithExtractor(ctx context.Context, localPath string, info fs.FileInfo, ext filesystem.Extractor) ([]*extractor.Package, error) {
	// Create a scan input centered at the system root directory,
	// to give access to the full filesystem for each extractor.
	absPath, err := filepath.Abs(localPath)
	if err != nil {
		return nil, err
	}

	file, err := os.Open(absPath)
	if err != nil {
		return nil, fmt.Errorf("%w", err)
	}
	defer file.Close()

	rootDir := getRootDir(absPath)
	si, err := createScanInput(file, absPath, rootDir, info)
	if err != nil {
		return nil, err
	}

	invs, err := ext.Extract(ctx, si)
	if err != nil {
		err = fmt.Errorf("could not parse %s: %w", localPath, err)
	}

	for i := range invs.Packages {
		// Set parent extractor
		invs.Packages[i].Plugins = append(invs.Packages[i].Plugins, ext.Name())

		// Make Location relative to the scan root as we are performing local scanning
		if path := invs.Packages[i].Location.PathOrEmpty(); path != "" {
			invs.Packages[i].Location.Descriptor.File.Path = filepath.Join(rootDir, path)
		}
	}

	slices.SortFunc(invs.Packages, inventorySort)
	invsCompact := slices.CompactFunc(invs.Packages, func(a, b *extractor.Package) bool {
		return inventorySort(a, b) == 0
	})

	return invsCompact, err
}

func createScanInput(reader io.Reader, path string, root string, fileInfo fs.FileInfo) (*filesystem.ScanInput, error) {
	// Rel will strip root from the input path.
	path, err := filepath.Rel(root, path)
	if err != nil {
		return nil, fmt.Errorf("%w", err)
	}

	si := filesystem.ScanInput{
		FS:     os.DirFS(root).(scalibrfs.FS),
		Path:   path,
		Root:   root,
		Reader: reader,
		Info:   fileInfo,
	}

	return &si, nil
}

// getRootDir returns the root directory on each system.
// On Unix systems, it'll be /
// On Windows, it will most likely be the drive (e.g. C:\)
func getRootDir(path string) string {
	if runtime.GOOS == "windows" {
		return filepath.VolumeName(path) + "\\"
	}

	if strings.HasPrefix(path, "/") {
		return "/"
	}

	return ""
}

// InventorySort is a comparator function for Inventories, to be used in
// tests with cmp.Diff to disregard the order in which the Inventories
// are reported.
func inventorySort(a, b *extractor.Package) int {
	// only compare paths, as including line numbers would stop
	// duplicate packages within a lockfile from being compacted
	aLoc := a.Location.PathOrEmpty()
	bLoc := b.Location.PathOrEmpty()

	var aExtr, bExtr string
	var aPURL, bPURL string

	aPURLStruct := converter.ToPURL(a)
	bPURLStruct := converter.ToPURL(b)

	if aPURLStruct != nil {
		aPURL = aPURLStruct.String()
	}

	if bPURLStruct != nil {
		bPURL = bPURLStruct.String()
	}

	aSourceCode := fmt.Sprintf("%v", a.SourceCode)
	bSourceCode := fmt.Sprintf("%v", b.SourceCode)

	return cmp.Or(
		cmp.Compare(aLoc, bLoc),
		cmp.Compare(a.Name, b.Name),
		cmp.Compare(a.Version, b.Version),
		cmp.Compare(aSourceCode, bSourceCode),
		cmp.Compare(aExtr, bExtr),
		cmp.Compare(aPURL, bPURL),
	)
}

func invToPackageDetails(invs []*extractor.Package, ecosystem Ecosystem) []PackageDetails {
	details := make([]PackageDetails, 0, len(invs))

	for _, inv := range invs {
		commit := ""

		if inv.SourceCode != nil {
			commit = inv.SourceCode.Commit
		}

		details = append(details, PackageDetails{
			Name:      inv.Name,
			Version:   inv.Version,
			Commit:    commit,
			Ecosystem: ecosystem,
			CompareAs: ecosystem,
		})
	}

	return details
}
