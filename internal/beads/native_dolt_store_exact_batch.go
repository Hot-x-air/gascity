package beads

import (
	"context"
	"errors"
	"fmt"

	beadslib "github.com/steveyegge/beads"
	"github.com/steveyegge/beads/issueops"
)

var _ ExactBatchGetter = (*NativeDoltStore)(nil)

// GetExactBatch reads ids by exact id: per chunk of nativeServerEdgeAnchorCap
// ids, one BatchGetter read and one edge read of the rows it found. The batch
// read looks every id up in wisps first, then asks issues for the ids it did
// not find there, for the row and its labels. A listing keyed on the ids runs
// its full-row query on both planes, though one is normally empty; even without
// counts it measured slower (16 ms against 15 ms for one id on 20k issues,
// gc-22wdjg). Each id it finds is answered as Get answers it,
// through Get's own conversion (beadFromNativeIssueDetails). It may not be
// thinner: a CachingStore installs what its backing's batch answers as that
// bead's Get row, edges and all (readBackingRows).
//
// Every id it does not answer is unresolved, in input order, for the caller's
// Get to settle: an id this store does not hold, a row the edge read reports
// gone (deleted between the two reads, where Get reports a miss), and a row
// whose metadata does not parse (Get reports that error itself).
//
// A backend that refuses either read reports ErrExactBatchGetUnsupported, and
// callers read per id.
func (s *NativeDoltStore) GetExactBatch(ids []string) (map[string]Bead, []string, error) {
	found := make(map[string]Bead, len(ids))
	var asked []string
	for _, id := range ids {
		// An empty anchor is a validation error to the edge read, not a miss.
		if id != "" {
			asked = append(asked, id)
		}
	}
	for start := 0; start < len(asked); start += nativeServerEdgeAnchorCap {
		chunk := asked[start:min(start+nativeServerEdgeAnchorCap, len(asked))]
		var rows map[string]Bead
		err := s.withReadRetry(func(ctx context.Context, storage beadslib.Storage) error {
			var err error
			rows, err = s.exactBatchChunk(ctx, storage, chunk)
			return err
		})
		if err != nil {
			var unsupported *beadslib.ErrUnsupported
			if errors.As(err, &unsupported) {
				return nil, nil, fmt.Errorf("%w: %w", ErrExactBatchGetUnsupported, err)
			}
			return nil, nil, fmt.Errorf("getting beads %v: %w", chunk, err)
		}
		for id, b := range rows {
			found[id] = b
		}
	}
	var unresolved []string
	for _, id := range ids {
		if _, ok := found[id]; !ok {
			unresolved = append(unresolved, id)
		}
	}
	return found, unresolved, nil
}

// exactBatchChunk is one chunk of GetExactBatch: the batch read, then the
// edges of the rows it found.
func (s *NativeDoltStore) exactBatchChunk(ctx context.Context, storage beadslib.Storage, ids []string) (map[string]Bead, error) {
	getter, err := storage.BatchGetter()
	if err != nil {
		return nil, err
	}
	result, err := getter.GetMany(ctx, issueops.GetManyRequest{IDs: ids})
	if err != nil {
		return nil, err
	}
	s.noteRows(len(result.Issues))
	byID := make(map[string]*issueops.Issue, len(result.Issues))
	for _, issue := range result.Issues {
		if issue != nil {
			byID[issue.ID] = issue
		}
	}
	var anchors []string
	for _, id := range ids {
		if _, ok := byID[id]; ok {
			anchors = append(anchors, id)
		}
	}
	out := make(map[string]Bead, len(anchors))
	if len(anchors) == 0 {
		return out, nil
	}
	edgeReader, err := storage.EdgeReader()
	if err != nil {
		return nil, err
	}
	edges, err := edgeReader.ReadEdges(ctx, issueops.EdgeReadRequest{IDs: anchors})
	if err != nil {
		return nil, err
	}
	for _, anchor := range edges.Anchors {
		issue, ok := byID[anchor.ID]
		if !ok || anchor.Missing {
			continue
		}
		bead, err := beadFromNativeIssueDetails(&issueops.IssueDetails{Issue: *issue, Labels: issue.Labels}, anchor)
		if err != nil {
			if isNativeIssueMetadataParseError(err) {
				continue
			}
			return nil, err
		}
		out[anchor.ID] = bead
	}
	return out, nil
}
