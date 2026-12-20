// Package logstore is the host log store: a directory of JSON-lines
// segment files. Segments are numbered by a rising sequence and never
// renamed, so a reader holding a segment number keeps its place while
// the writer rotates; whole closed segments are deleted by size and age.
package logstore

import (
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
)

var segmentPattern = regexp.MustCompile(`^[0-9]{8,}\.jsonl$`)

// segmentName is the file name of segment seq.
func segmentName(seq uint64) string {
	return fmt.Sprintf("%08d.jsonl", seq)
}

// listSegments returns the sequence numbers of the segment files in
// dir, ascending. Other entries are ignored.
func listSegments(dir string) ([]uint64, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("list segments in %s: %w", dir, err)
	}
	var seqs []uint64
	for _, e := range entries {
		name := e.Name()
		if !e.Type().IsRegular() || !segmentPattern.MatchString(name) {
			continue
		}
		seq, err := strconv.ParseUint(name[:len(name)-len(".jsonl")], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("segment %s in %s: %w", name, dir, err)
		}
		seqs = append(seqs, seq)
	}
	slices.Sort(seqs)
	return seqs, nil
}
