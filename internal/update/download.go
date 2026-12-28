package update

import (
	"archive/zip"
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// Limits on what an update downloads and unpacks. Release archives are
// about 12 MB and unpack to about 40 MB.
const (
	maxArchive  = 512 << 20
	maxUnpacked = 1 << 30
	maxSums     = 64 << 10
)

// Download fetches the release archive for in, checks it against the
// release's checksums.txt (and GitHub's digest of the file), and unpacks it.
// It returns the folder holding the new files, laid out like in.Dir.
// progress, if not nil, is called as the archive arrives.
func (in *Install) Download(ctx context.Context, client *http.Client, r *Release, progress func(done, total int64)) (stage string, err error) {
	name := AssetName(r.Version, in.goos, in.goarch)
	archive, sums := findAsset(r, name), findAsset(r, "checksums.txt")
	if archive == nil || sums == nil {
		return "", fmt.Errorf("release %s has no %s with checksums.txt", r.Version, name)
	}
	if archive.Size > maxArchive {
		return "", fmt.Errorf("%s is %d bytes, more than an update may be", name, archive.Size)
	}

	sumsBody, err := fetch(ctx, client, sums.URL, maxSums)
	if err != nil {
		return "", fmt.Errorf("download checksums.txt: %w", err)
	}
	want, err := checksumFor(sumsBody, name)
	if err != nil {
		return "", err
	}
	if d, ok := strings.CutPrefix(archive.Digest, "sha256:"); ok && !strings.EqualFold(d, want) {
		return "", fmt.Errorf("%s: GitHub's digest %s does not match checksums.txt %s", name, d, want)
	}

	work := filepath.Join(in.Dir, workDirName)
	if err := os.RemoveAll(work); err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(work)
		}
	}()
	if err := os.MkdirAll(work, 0o755); err != nil {
		return "", err
	}
	zipPath := filepath.Join(work, name)
	if err := downloadTo(ctx, client, archive, zipPath, want, progress); err != nil {
		return "", err
	}
	stage = filepath.Join(work, "new")
	if err := unpack(zipPath, stage, in.Exe); err != nil {
		return "", fmt.Errorf("unpack %s: %w", name, err)
	}
	return stage, nil
}

func findAsset(r *Release, name string) *Asset {
	for i := range r.Assets {
		if r.Assets[i].Name == name {
			return &r.Assets[i]
		}
	}
	return nil
}

func get(ctx context.Context, client *http.Client, url string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "spareglass-updater")
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		res.Body.Close()
		return nil, fmt.Errorf("GET %s: %s", url, res.Status)
	}
	return res, nil
}

func fetch(ctx context.Context, client *http.Client, url string, limit int64) ([]byte, error) {
	res, err := get(ctx, client, url)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err == nil && int64(len(b)) > limit {
		err = fmt.Errorf("more than %d bytes", limit)
	}
	return b, err
}

// checksumFor finds name in a goreleaser checksums.txt ("<sha256>  <name>").
func checksumFor(sums []byte, name string) (string, error) {
	sc := bufio.NewScanner(strings.NewReader(string(sums)))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 2 && f[1] == name {
			if b, err := hex.DecodeString(f[0]); err != nil || len(b) != sha256.Size {
				return "", fmt.Errorf("checksums.txt: bad checksum for %s", name)
			}
			return strings.ToLower(f[0]), nil
		}
	}
	return "", fmt.Errorf("checksums.txt has no line for %s", name)
}

type progressWriter struct {
	done, total int64
	report      func(done, total int64)
}

func (p *progressWriter) Write(b []byte) (int, error) {
	p.done += int64(len(b))
	if p.report != nil {
		p.report(p.done, p.total)
	}
	return len(b), nil
}

func downloadTo(ctx context.Context, client *http.Client, a *Asset, dst, wantSum string, progress func(done, total int64)) error {
	res, err := get(ctx, client, a.URL)
	if err != nil {
		return fmt.Errorf("download %s: %w", a.Name, err)
	}
	defer res.Body.Close()
	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h, &progressWriter{total: a.Size, report: progress}), io.LimitReader(res.Body, maxArchive+1))
	if err != nil {
		return fmt.Errorf("download %s: %w", a.Name, err)
	}
	if n > maxArchive || (a.Size > 0 && n != a.Size) {
		return fmt.Errorf("download %s: got %d bytes, want %d", a.Name, n, a.Size)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != wantSum {
		return fmt.Errorf("download %s: checksum %s does not match checksums.txt %s", a.Name, got, wantSum)
	}
	return f.Close()
}

// unpack extracts a release zip, whose files all sit in one top folder
// (spareglass_<version>_mac/...), into dst without that folder. It accepts
// only regular files and folders inside the top folder, so an archive cannot
// write outside dst (Zip Slip) or plant links, and it stops past maxUnpacked
// bytes. exe must be among the files.
func unpack(zipPath, dst, exe string) error {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return err
	}
	defer zr.Close()
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	var top string
	var total int64
	for _, f := range zr.File {
		name := strings.TrimSuffix(f.Name, "/")
		if name == "" || strings.ContainsAny(name, `\:`) || path.IsAbs(name) || path.Clean(name) != name || name == ".." || strings.HasPrefix(name, "../") {
			return fmt.Errorf("unsafe path %q", f.Name)
		}
		first, rel, inside := strings.Cut(name, "/")
		if top == "" {
			top = first
		} else if first != top {
			return fmt.Errorf("%q is outside the top folder %q", f.Name, top)
		}
		mode := f.Mode()
		if mode.IsDir() {
			continue
		}
		if !inside {
			return fmt.Errorf("%q is outside the top folder", f.Name)
		}
		if !mode.IsRegular() {
			return fmt.Errorf("%q is not a regular file", f.Name)
		}
		n, err := unpackFile(f, filepath.Join(dst, filepath.FromSlash(rel)), maxUnpacked-total)
		total += n
		if err != nil {
			return err
		}
	}
	if _, err := os.Stat(filepath.Join(dst, exe)); err != nil {
		return fmt.Errorf("the archive has no %s", exe)
	}
	return nil
}

func unpackFile(f *zip.File, dst string, budget int64) (int64, error) {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return 0, err
	}
	rc, err := f.Open()
	if err != nil {
		return 0, err
	}
	defer rc.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, f.Mode().Perm()|0o600)
	if err != nil {
		return 0, err
	}
	defer out.Close()
	n, err := io.Copy(out, io.LimitReader(rc, budget+1))
	if err != nil {
		return n, fmt.Errorf("%s: %w", f.Name, err)
	}
	if n > budget {
		return n, errors.New("the archive unpacks to more than an update may be")
	}
	return n, out.Close()
}
