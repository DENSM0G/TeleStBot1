package packer

import (
	"archive/zip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode"
)

type Archive struct {
	Path       string
	UploadName string
	Size       int64
}

type fileEntry struct {
	DiskPath string
	ZipPath  string
	Size     int64
}

type folderBucket struct {
	Key       string
	Files     []fileEntry
	TotalSize int64
}

type archivePlan struct {
	Keys    []string
	Files   []fileEntry
	PartNum int // 0 = no _partN suffix
}

// Related format families used when MERGE_ARCHIVES=0
var formatFamilies = [][]string{
	{"original"},
	{"png", "apng"},
	{"webp"},
	{"gif_50fps", "gif_30fps", "gif_15fps"},
	{"webm_vp9", "webm_av1"},
	{"mp4"},
}

func SanitizePackName(displayTitle, fallbackShortName string, maxLen int) string {
	clean := sanitizeRunes(displayTitle, maxLen)
	if clean != "" {
		return clean
	}
	clean = sanitizeRunes(fallbackShortName, maxLen)
	if clean != "" {
		return clean
	}
	return "stickers"
}

func sanitizeRunes(s string, maxLen int) string {
	var b strings.Builder
	prevSep := false
	for _, r := range strings.TrimSpace(s) {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
			prevSep = false
		case r == '-':
			if !prevSep && b.Len() > 0 {
				b.WriteRune('-')
				prevSep = true
			}
		case unicode.IsSpace(r) || r == '_' || r == '.' || r == '/' || r == '\\':
			if !prevSep && b.Len() > 0 {
				b.WriteRune('_')
				prevSep = true
			}
		}
	}

	res := strings.Trim(b.String(), "_-")
	runes := []rune(res)
	if len(runes) > maxLen {
		res = strings.Trim(string(runes[:maxLen]), "_-")
	}
	return res
}

func BuildArchives(
	outRoot string,
	archiveDir string,
	packPrefix string,
	maxBytes int64,
	mergeAll bool,
) ([]Archive, error) {
	buckets, err := scanBuckets(outRoot)
	if err != nil {
		return nil, err
	}
	if len(buckets) == 0 {
		return nil, fmt.Errorf("no output files generated")
	}

	var plans []archivePlan
	if mergeAll {
		plans = planMerged(buckets, maxBytes)
	} else {
		plans = planByFamily(buckets, maxBytes)
	}

	archives := make([]Archive, 0, len(plans))
	for i, p := range plans {
		tag := formatListTag(p.Keys)
		name := fmt.Sprintf("%s_%s", packPrefix, tag)
		if p.PartNum > 0 {
			name = fmt.Sprintf("%s_part%d", name, p.PartNum)
		}
		uploadName := name + ".zip"
		diskPath := filepath.Join(archiveDir, fmt.Sprintf("archive_%03d.zip", i+1))

		size, err := writeZipStore(diskPath, p.Files)
		if err != nil {
			return nil, err
		}
		archives = append(archives, Archive{
			Path:       diskPath,
			UploadName: uploadName,
			Size:       size,
		})
	}

	return archives, nil
}

func scanBuckets(outRoot string) (map[string]*folderBucket, error) {
	buckets := make(map[string]*folderBucket)
	for _, fam := range formatFamilies {
		for _, key := range fam {
			dir := filepath.Join(outRoot, key)
			entries, err := os.ReadDir(dir)
			if err != nil {
				if os.IsNotExist(err) {
					continue
				}
				return nil, err
			}

			var files []fileEntry
			var total int64
			for _, e := range entries {
				if e.IsDir() {
					continue
				}
				info, err := e.Info()
				if err != nil {
					return nil, err
				}
				zipPath := key + "/" + e.Name()
				sz := estimatedEntrySize(info.Size(), zipPath)
				files = append(files, fileEntry{
					DiskPath: filepath.Join(dir, e.Name()),
					ZipPath:  zipPath,
					Size:     sz,
				})
				total += sz
			}
			if len(files) == 0 {
				continue
			}

			sort.Slice(files, func(i, j int) bool {
				return files[i].ZipPath < files[j].ZipPath
			})

			buckets[key] = &folderBucket{
				Key:       key,
				Files:     files,
				TotalSize: total,
			}
		}
	}
	return buckets, nil
}

func planByFamily(buckets map[string]*folderBucket, maxBytes int64) []archivePlan {
	limit := effectiveLimit(maxBytes)
	var plans []archivePlan

	for _, fam := range formatFamilies {
		var present []*folderBucket
		var famTotal int64
		for _, key := range fam {
			if b, ok := buckets[key]; ok {
				present = append(present, b)
				famTotal += b.TotalSize
			}
		}
		if len(present) == 0 {
			continue
		}

		if famTotal <= limit {
			p := archivePlan{}
			for _, b := range present {
				p.Keys = append(p.Keys, b.Key)
				p.Files = append(p.Files, b.Files...)
			}
			plans = append(plans, p)
			continue
		}

		for _, b := range present {
			plans = append(plans, splitBucket(b, limit)...)
		}
	}
	return plans
}

func planMerged(buckets map[string]*folderBucket, maxBytes int64) []archivePlan {
	limit := effectiveLimit(maxBytes)

	var ordered []*folderBucket
	var grandTotal int64
	for _, fam := range formatFamilies {
		for _, key := range fam {
			if b, ok := buckets[key]; ok {
				ordered = append(ordered, b)
				grandTotal += b.TotalSize
			}
		}
	}

	if grandTotal <= limit {
		p := archivePlan{}
		for _, b := range ordered {
			p.Keys = append(p.Keys, b.Key)
			p.Files = append(p.Files, b.Files...)
		}
		return []archivePlan{p}
	}

	type bin struct {
		keys  []string
		files []fileEntry
		size  int64
	}
	var bins []*bin
	var oversized []*folderBucket

	for _, b := range ordered {
		if b.TotalSize > limit {
			oversized = append(oversized, b)
			continue
		}
		placed := false
		for _, bn := range bins {
			if bn.size+b.TotalSize <= limit {
				bn.keys = append(bn.keys, b.Key)
				bn.files = append(bn.files, b.Files...)
				bn.size += b.TotalSize
				placed = true
				break
			}
		}
		if !placed {
			bins = append(bins, &bin{
				keys:  []string{b.Key},
				files: append([]fileEntry(nil), b.Files...),
				size:  b.TotalSize,
			})
		}
	}

	var plans []archivePlan
	for _, bn := range bins {
		plans = append(plans, archivePlan{
			Keys:  bn.keys,
			Files: bn.files,
		})
	}
	for _, b := range oversized {
		plans = append(plans, splitBucket(b, limit)...)
	}
	return plans
}

func splitBucket(b *folderBucket, limit int64) []archivePlan {
	if b.TotalSize <= limit {
		return []archivePlan{{
			Keys:  []string{b.Key},
			Files: b.Files,
		}}
	}

	var parts []archivePlan
	var cur []fileEntry
	var curSize int64
	partNum := 1

	for _, fe := range b.Files {
		if len(cur) > 0 && curSize+fe.Size > limit {
			parts = append(parts, archivePlan{
				Keys:    []string{b.Key},
				Files:   cur,
				PartNum: partNum,
			})
			partNum++
			cur = nil
			curSize = 0
		}
		cur = append(cur, fe)
		curSize += fe.Size
	}
	if len(cur) > 0 {
		parts = append(parts, archivePlan{
			Keys:    []string{b.Key},
			Files:   cur,
			PartNum: partNum,
		})
	}
	return parts
}

func formatListTag(keys []string) string {
	var parts []string
	prevPrefix := ""

	for _, k := range keys {
		switch {
		case strings.HasPrefix(k, "gif_"):
			if prevPrefix == "gif" {
				parts = append(parts, strings.TrimPrefix(k, "gif_"))
			} else {
				parts = append(parts, k)
			}
			prevPrefix = "gif"
		case strings.HasPrefix(k, "webm_"):
			if prevPrefix == "webm" {
				parts = append(parts, strings.TrimPrefix(k, "webm_"))
			} else {
				parts = append(parts, k)
			}
			prevPrefix = "webm"
		default:
			parts = append(parts, k)
			prevPrefix = ""
		}
	}
	return strings.Join(parts, "_")
}

func effectiveLimit(maxBytes int64) int64 {
	const archiveOverhead = 4096
	if maxBytes > archiveOverhead {
		return maxBytes - archiveOverhead
	}
	return maxBytes
}

func estimatedEntrySize(rawSize int64, zipPath string) int64 {
	return rawSize + int64(len(zipPath)*2+128)
}

func writeZipStore(dstPath string, files []fileEntry) (int64, error) {
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
		return 0, err
	}

	out, err := os.Create(dstPath)
	if err != nil {
		return 0, err
	}

	zw := zip.NewWriter(out)
	for _, fe := range files {
		if err := addFileStore(zw, fe); err != nil {
			_ = zw.Close()
			_ = out.Close()
			_ = os.Remove(dstPath)
			return 0, err
		}
	}

	if err := zw.Close(); err != nil {
		_ = out.Close()
		_ = os.Remove(dstPath)
		return 0, err
	}
	info, err := out.Stat()
	if err != nil {
		_ = out.Close()
		return 0, err
	}
	if err := out.Close(); err != nil {
		return 0, err
	}
	return info.Size(), nil
}

func addFileStore(zw *zip.Writer, fe fileEntry) error {
	src, err := os.Open(fe.DiskPath)
	if err != nil {
		return err
	}
	defer src.Close()

	info, err := src.Stat()
	if err != nil {
		return err
	}
	hdr, err := zip.FileInfoHeader(info)
	if err != nil {
		return err
	}
	hdr.Name = fe.ZipPath
	hdr.Method = zip.Store

	w, err := zw.CreateHeader(hdr)
	if err != nil {
		return err
	}
	_, err = io.Copy(w, src)
	return err
}
