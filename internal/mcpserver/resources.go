package mcpserver

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/redact"
	"github.com/lonegunmanb/sofa/nib/session"
)

const (
	// maxArtifactDownloadBytes is the hard ceiling of a single artifact download. Anything larger is
	// reported as metadata only: an MCP client must never be able to pull an unbounded archive.
	maxArtifactDownloadBytes = 16 << 20
	// maxArtifactTextBytes caps the text payload returned for one artifact entry.
	maxArtifactTextBytes = 64 << 10
	// maxArtifactEntries caps the directory listing of one artifact.
	maxArtifactEntries = 200
	// maxStructuredResourceBytes caps JSON resource payloads (topology).
	maxStructuredResourceBytes = 256 << 10
	// maxTimelineBytes caps the interleaved timeline resource.
	maxTimelineBytes = 256 << 10
	// artifactTextTruncationMarker is appended when a single-file payload exceeds the text ceiling.
	// It is part of the returned bytes, so callers may not add it on top of a full-length prefix.
	artifactTextTruncationMarker = "\n...[TRUNCATED at 65536 bytes]"
)

const (
	resourceWorkersCapacity = "sofa://workers/capacity"
	resourceTopology        = "sofa://runs/{run_id}/topology"
	resourceTimeline        = "sofa://runs/{run_id}/nodes/{node_addr}/timeline"
	resourceArtifact        = "sofa://runs/{run_id}/artifacts/{artifact_id}"
)

func registerResources(server *mcp.Server, h *Handler) {
	server.AddResource(&mcp.Resource{
		URI:         resourceWorkersCapacity,
		Name:        "workers-capacity",
		Title:       "Worker capacity",
		Description: "Scheduler capacity, active leases, drain reservations and the pending claim queue.",
		MIMEType:    "application/json",
	}, h.readWorkersCapacity)

	server.AddResourceTemplate(&mcp.ResourceTemplate{
		URITemplate: resourceTopology,
		Name:        "run-topology",
		Title:       "Run DAG topology",
		Description: "Node addresses, kinds, statuses and dependency edges of one run.",
		MIMEType:    "application/json",
	}, func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return h.readRunResource(ctx, req, "topology", h.readTopology)
	})

	server.AddResourceTemplate(&mcp.ResourceTemplate{
		URITemplate: resourceTimeline,
		Name:        "node-timeline",
		Title:       "Node interleaved timeline",
		Description: "Checkpoint diaries and node board conversation merged into one ascending timeline.",
		MIMEType:    "text/markdown",
	}, func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return h.readNodeResource(ctx, req, "timeline", h.readTimeline)
	})

	server.AddResourceTemplate(&mcp.ResourceTemplate{
		URITemplate: resourceArtifact,
		Name:        "run-artifact",
		Title:       "Published run artifact",
		Description: "Bounded, redacted view of one published artifact. HTML is never returned as source.",
		MIMEType:    "application/json",
	}, func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return h.readArtifactResource(ctx, req)
	})
}

// ---------------------------------------------------------------- URI parsing

// sofaURIPath splits a sofa:// URI into its decoded path segments. The first path element of a
// URI with a host component is the host itself, so "sofa://runs/a/topology" yields [runs a topology].
//
// The escaped path is split *before* each segment is decoded, so a node address containing `/`, `%`
// or a space round-trips: decoding the whole path first would turn an encoded separator into a real
// segment boundary and would decode an encoded literal `%` twice.
func sofaURIPath(raw string) ([]string, error) {
	parsed, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid resource uri %q: %w", raw, err)
	}
	if !strings.EqualFold(parsed.Scheme, "sofa") {
		return nil, fmt.Errorf("unsupported resource scheme %q", parsed.Scheme)
	}
	segments := make([]string, 0, 5)
	// A host component is returned already unescaped by url.Parse, so it is used verbatim.
	if parsed.Host != "" {
		segments = append(segments, parsed.Host)
	}
	for _, part := range strings.Split(strings.Trim(parsed.EscapedPath(), "/"), "/") {
		if part == "" {
			continue
		}
		decoded, decodeErr := url.PathUnescape(part)
		if decodeErr != nil {
			return nil, fmt.Errorf("invalid resource uri %q: %w", raw, decodeErr)
		}
		segments = append(segments, decoded)
	}
	return segments, nil
}

func (h *Handler) readRunResource(ctx context.Context, req *mcp.ReadResourceRequest, leaf string,
	read func(context.Context, string, string) (*mcp.ReadResourceResult, error)) (*mcp.ReadResourceResult, error) {
	uri := resourceURI(req)
	segments, err := sofaURIPath(uri)
	if err != nil || len(segments) != 3 || segments[0] != "runs" || segments[2] != leaf || segments[1] == "" {
		return nil, mcp.ResourceNotFoundError(uri)
	}
	return read(ctx, uri, segments[1])
}

func (h *Handler) readNodeResource(ctx context.Context, req *mcp.ReadResourceRequest, leaf string,
	read func(context.Context, string, string, string) (*mcp.ReadResourceResult, error)) (*mcp.ReadResourceResult, error) {
	uri := resourceURI(req)
	segments, err := sofaURIPath(uri)
	if err != nil || len(segments) < 5 || segments[0] != "runs" || segments[2] != "nodes" || segments[len(segments)-1] != leaf {
		return nil, mcp.ResourceNotFoundError(uri)
	}
	nodeAddr := strings.Join(segments[3:len(segments)-1], "/")
	if segments[1] == "" || nodeAddr == "" {
		return nil, mcp.ResourceNotFoundError(uri)
	}
	return read(ctx, uri, segments[1], nodeAddr)
}

func resourceURI(req *mcp.ReadResourceRequest) string {
	if req == nil {
		return ""
	}
	return strings.TrimSpace(req.Params.URI)
}

func textResult(uri, mimeType, text string) *mcp.ReadResourceResult {
	return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{
		URI:      uri,
		MIMEType: mimeType,
		Text:     text,
	}}}
}

// ---------------------------------------------------------------- workers capacity

func (h *Handler) readWorkersCapacity(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
	if err := h.requireService(); err != nil {
		return nil, err
	}
	uri := resourceURI(req)
	raw, err := h.svc.MCPWorkerCapacity(ctx)
	if err != nil {
		return nil, fmt.Errorf("workers capacity unavailable: %w", err)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		raw = json.RawMessage(`{"workers":[],"pending_claims":[],"unavailable":true}`)
	}
	return textResult(uri, "application/json", string(raw)), nil
}

// ---------------------------------------------------------------- topology

type topologyNode struct {
	NodeAddr          string   `json:"node_addr"`
	Kind              string   `json:"kind,omitempty"`
	Status            string   `json:"status"`
	CurrentEpoch      uint64   `json:"current_epoch,omitempty"`
	DependsOn         []string `json:"depends_on,omitempty"`
	ParentDynamicAddr string   `json:"parent_dynamic_addr,omitempty"`
	WorkBranch        string   `json:"work_branch,omitempty"`
	CommitSHA         string   `json:"commit_sha,omitempty"`
	ErrorMessage      string   `json:"error_message,omitempty"`
}

type topologyPayload struct {
	RunID     string         `json:"run_id"`
	Namespace string         `json:"namespace,omitempty"`
	Status    string         `json:"status,omitempty"`
	NodeCount int            `json:"node_count"`
	Truncated bool           `json:"truncated,omitempty"`
	Nodes     []topologyNode `json:"nodes"`
}

func (h *Handler) readTopology(ctx context.Context, uri, runID string) (*mcp.ReadResourceResult, error) {
	if err := h.requireService(); err != nil {
		return nil, err
	}
	projection, err := h.svc.MCPRunDetail(ctx, RunDetailQuery{RunID: runID})
	if err != nil {
		return nil, fmt.Errorf("run %q topology unavailable: %w", runID, err)
	}
	if projection == nil {
		return nil, mcp.ResourceNotFoundError(uri)
	}

	nodes := buildTopologyNodes(projection)
	payload, err := fitTopologyNodes(nodes, projection)
	if err != nil {
		return nil, err
	}
	text, err := jsonText(payload)
	if err != nil {
		return nil, err
	}
	text, err = shrinkTopologyDocument(&payload, text)
	if err != nil {
		return nil, err
	}
	return textResult(uri, "application/json", text), nil
}

func buildTopologyNodes(projection *RunProjection) []topologyNode {
	nodes := make([]topologyNode, 0, len(projection.Nodes))
	for _, node := range projection.Nodes {
		addr := strings.TrimSpace(node.CanonicalAddress)
		if addr == "" {
			addr = strings.TrimSpace(node.Address)
		}
		nodes = append(nodes, topologyNode{
			NodeAddr:          addr,
			Kind:              node.Kind,
			Status:            string(node.Status),
			CurrentEpoch:      node.CurrentEpoch,
			DependsOn:         append([]string(nil), node.DependsOn...),
			ParentDynamicAddr: node.ParentDynamicAddr,
			WorkBranch:        node.WorkBranch,
			CommitSHA:         node.CommitSHA,
			ErrorMessage:      node.ErrorMessage,
		})
	}
	sort.SliceStable(nodes, func(i, j int) bool { return nodes[i].NodeAddr < nodes[j].NodeAddr })
	return nodes
}

// fitTopologyNodes truncates node-by-node so the emitted JSON always stays parseable: a byte cut
// through a JSON document would turn a size guard into a client-side parse error.
func fitTopologyNodes(nodes []topologyNode, projection *RunProjection) (topologyPayload, error) {
	payload := topologyPayload{
		RunID:     projection.RunID,
		Namespace: projection.Namespace,
		Status:    string(projection.Status),
		NodeCount: len(nodes),
		Nodes:     []topologyNode{},
	}
	// The budget covers the whole serialized document, not just the node bodies: the run metadata,
	// the array punctuation and the `truncated` flag all count against the frozen ceiling. The
	// envelope is measured with the worst-case flag set so the estimate is never optimistic.
	envelope := topologyPayload{
		RunID:     projection.RunID,
		Namespace: projection.Namespace,
		Status:    string(projection.Status),
		NodeCount: len(nodes),
		Truncated: true,
		Nodes:     []topologyNode{},
	}
	envelopeText, envelopeErr := jsonText(envelope)
	if envelopeErr != nil {
		return topologyPayload{}, envelopeErr
	}
	budget := maxStructuredResourceBytes - len(envelopeText)
	for _, node := range nodes {
		encoded, encodeErr := json.Marshal(node)
		if encodeErr != nil {
			return topologyPayload{}, fmt.Errorf("encode topology node %q: %w", node.NodeAddr, encodeErr)
		}
		cost := len(encoded)
		if len(payload.Nodes) > 0 {
			cost++ // array separator
		}
		if cost > budget {
			payload.Truncated = true
			break
		}
		budget -= cost
		payload.Nodes = append(payload.Nodes, node)
	}
	return payload, nil
}

// shrinkTopologyDocument re-measures the real document and sheds trailing nodes, then clips the
// longest metadata field, until the whole payload fits the frozen ceiling.
func shrinkTopologyDocument(payload *topologyPayload, text string) (string, error) {
	var err error
	// Safety net: the estimate above is exact for compact JSON, but re-measure the real document and
	// shed trailing nodes until it fits so the ceiling can never be exceeded.
	for len(text) > maxStructuredResourceBytes && len(payload.Nodes) > 0 {
		payload.Truncated = true
		payload.Nodes = payload.Nodes[:len(payload.Nodes)-1]
		if text, err = jsonText(*payload); err != nil {
			return "", err
		}
	}
	// A node-less document can still be over budget: the free-form metadata (namespace, run id,
	// status) is carried verbatim and a namespace is not length-bounded anywhere upstream. Clip the
	// longest metadata field by the remaining overflow, rune-aligned, and re-measure until the whole
	// document fits, so an oversized run name degrades into a shorter string instead of an unbounded
	// response. Every removed byte shortens the encoded document by at least one byte, so the loop
	// converges; the guard is only there to keep a hypothetical encoding surprise from spinning.
	for guard := 0; len(text) > maxStructuredResourceBytes && guard < 8; guard++ {
		field := longestTopologyMetadata(payload)
		if field == nil {
			break
		}
		payload.Truncated = true
		overflow := len(text) - maxStructuredResourceBytes + 1
		keep := len(*field) - overflow
		if keep < 0 {
			keep = 0
		}
		*field = (*field)[:clampRuneCut(*field, keep)]
		if text, err = jsonText(*payload); err != nil {
			return "", err
		}
	}
	return text, nil
}

// longestTopologyMetadata returns the payload's longest free-form metadata field, or nil when every
// field is already empty.
func longestTopologyMetadata(payload *topologyPayload) *string {
	longest := &payload.Namespace
	for _, candidate := range []*string{&payload.RunID, &payload.Status} {
		if len(*candidate) > len(*longest) {
			longest = candidate
		}
	}
	if len(*longest) == 0 {
		return nil
	}
	return longest
}

// ---------------------------------------------------------------- timeline

func (h *Handler) readTimeline(ctx context.Context, uri, runID, nodeAddr string) (*mcp.ReadResourceResult, error) {
	if err := h.requireService(); err != nil {
		return nil, err
	}
	projection, err := h.svc.MCPNodeDetail(ctx, NodeDetailQuery{RunID: runID, NodeAddr: nodeAddr})
	if err != nil {
		return nil, fmt.Errorf("node %q timeline unavailable: %w", nodeAddr, err)
	}
	if projection == nil {
		return nil, mcp.ResourceNotFoundError(uri)
	}

	checkpoints := make([]session.TimelineCheckpoint, 0, len(projection.Checkpoints))
	for _, cp := range projection.Checkpoints {
		if cp.Status != checkpoint.StatusComplete || strings.TrimSpace(cp.FinalSHA) == "" {
			continue
		}
		checkpoints = append(checkpoints, session.TimelineCheckpoint{
			Seq:         cp.Seq,
			TimelineSeq: cp.TimelineSeq,
			Epoch:       cp.Epoch,
			FinalSHA:    cp.FinalSHA,
			Diary:       cp.Diary,
		})
	}

	header := fmt.Sprintf("## Node Timeline: %s\n\n", projection.NodeAddr)
	body := session.FormatInterleavedTimeline(checkpoints, projection.Conversation, 0)
	if body == "" {
		body = "_No checkpoints or board conversation recorded._\n\n"
	}
	// Every branch — including the empty timeline — is subject to the same byte ceiling.
	text := capText(header+body, maxTimelineBytes, "\n\n--- [TRUNCATED at 262144 bytes] ---")
	return textResult(uri, "text/markdown", text), nil
}

// capText returns text unchanged when it fits, otherwise a prefix that ends on a rune boundary
// followed by marker. The marker is charged against limit, so the returned string never exceeds the
// frozen byte ceiling.
func capText(text string, limit int, marker string) string {
	if len(text) <= limit {
		return text
	}
	cut := clampRuneCut(text, limit-len(marker))
	return text[:cut] + marker
}

// clampRuneCut returns the largest rune-aligned cut position at or below limit.
func clampRuneCut(text string, limit int) int {
	if limit >= len(text) {
		return len(text)
	}
	if limit < 0 {
		return 0
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return cut
}

// ---------------------------------------------------------------- artifacts

// artifactOmission is the metadata-only projection returned whenever content must not be emitted.
type artifactOmission struct {
	RunID          string `json:"run_id"`
	NodeAddr       string `json:"node_addr,omitempty"`
	ArtifactID     string `json:"artifact_id"`
	Name           string `json:"name,omitempty"`
	RelPath        string `json:"rel_path,omitempty"`
	Type           string `json:"type,omitempty"`
	SizeBytes      int64  `json:"size_bytes"`
	ContentOmitted bool   `json:"content_omitted"`
	Reason         string `json:"reason"`
	Deeplink       string `json:"deeplink"`
}

// artifactEntry is one file of a directory artifact listing.
type artifactEntry struct {
	Path  string `json:"path"`
	Bytes int64  `json:"bytes"`
}

type artifactListing struct {
	RunID          string          `json:"run_id"`
	NodeAddr       string          `json:"node_addr,omitempty"`
	ArtifactID     string          `json:"artifact_id"`
	Name           string          `json:"name,omitempty"`
	RelPath        string          `json:"rel_path,omitempty"`
	Type           string          `json:"type"`
	SizeBytes      int64           `json:"size_bytes"`
	EntryCount     int             `json:"entry_count"`
	Truncated      bool            `json:"truncated"`
	Entries        []artifactEntry `json:"entries"`
	ContentOmitted bool            `json:"content_omitted,omitempty"`
	Reason         string          `json:"reason,omitempty"`
	Deeplink       string          `json:"deeplink"`
}

func (h *Handler) readArtifactResource(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
	uri := resourceURI(req)
	segments, err := sofaURIPath(uri)
	if err != nil || len(segments) != 4 || segments[0] != "runs" || segments[2] != "artifacts" ||
		segments[1] == "" || segments[3] == "" {
		return nil, mcp.ResourceNotFoundError(uri)
	}
	if err := h.requireService(); err != nil {
		return nil, err
	}
	runID, artifactID := segments[1], segments[3]

	projection, err := h.svc.MCPFindArtifact(ctx, ArtifactQuery{RunID: runID, ArtifactID: artifactID})
	if err != nil {
		return nil, fmt.Errorf("artifact %q unavailable: %w", artifactID, err)
	}
	if projection == nil {
		return nil, mcp.ResourceNotFoundError(uri)
	}
	art := projection.Artifact
	deeplink := runDeeplink(runID, projection.NodeAddr)

	omit := func(reason string, sizeBytes int64) (*mcp.ReadResourceResult, error) {
		return artifactOmissionResult(uri, projection, sizeBytes, reason, deeplink)
	}
	// Agent-authored HTML is served to the dashboard through a ticketed, sandboxed preview only.
	// Returning the source here would hand an MCP client the exact XSS payload the CSP contains.
	// The guard runs before the size gate: a declared-HTML artifact is refused with zero content
	// access, so not even a Stat is performed for it.
	if isHTMLArtifact(art) {
		return omit("html_preview_only", art.SizeBytes)
	}
	// The size policy runs before any download: a declared oversize artifact must never open a
	// blob handle, so a hostile producer cannot exhaust the control plane's memory.
	sizeBytes := art.SizeBytes
	if sizeBytes <= 0 {
		// Without an established size no download may start: an unknown size could be arbitrarily
		// large, so the resource fails closed instead of guessing.
		if h.blobs == nil {
			return omit("size_unknown", 0)
		}
		key := artifactBlobKey(art, runID, artifactID)
		meta, statErr := h.blobs.Stat(ctx, key)
		if statErr != nil {
			if errors.Is(statErr, blob.ErrNotFound) {
				return nil, mcp.ResourceNotFoundError(uri)
			}
			return omit("size_unknown", 0)
		}
		sizeBytes = meta.SizeBytes
	}
	if sizeBytes <= 0 {
		return omit("size_unknown", 0)
	}
	if sizeBytes > maxArtifactDownloadBytes {
		return omit("size_limit", sizeBytes)
	}
	if h.blobs == nil {
		return omit("blob_store_unavailable", sizeBytes)
	}

	rc, _, err := h.blobs.Get(ctx, artifactBlobKey(art, runID, artifactID), art.SHA256)
	if err != nil {
		if errors.Is(err, blob.ErrNotFound) {
			return nil, mcp.ResourceNotFoundError(uri)
		}
		return nil, fmt.Errorf("artifact %q unavailable: %w", artifactID, err)
	}
	raw, readErr := io.ReadAll(io.LimitReader(rc, maxArtifactDownloadBytes+1))
	_ = rc.Close()
	if readErr != nil {
		return nil, fmt.Errorf("artifact %q unreadable: %w", artifactID, readErr)
	}
	if len(raw) > maxArtifactDownloadBytes {
		// A producer that lied about SizeBytes must not bypass the ceiling.
		return omit("size_limit", int64(len(raw)))
	}

	if art.Type == "directory" {
		return h.readArtifactDirectory(ctx, uri, runID, projection, raw, sizeBytes, deeplink)
	}
	return h.readArtifactFile(ctx, uri, projection, raw, sizeBytes, deeplink)
}

func (h *Handler) readArtifactDirectory(ctx context.Context, uri, runID string, projection *ArtifactProjection,
	raw []byte, sizeBytes int64, deeplink string) (*mcp.ReadResourceResult, error) {
	art := projection.Artifact
	listing := artifactListing{
		RunID:      runID,
		NodeAddr:   projection.NodeAddr,
		ArtifactID: art.ID,
		Name:       art.Name,
		RelPath:    art.RelPath,
		Type:       art.Type,
		SizeBytes:  sizeBytes,
		Entries:    []artifactEntry{},
		Deeplink:   deeplink,
	}
	zr, err := openArtifactZip(raw)
	if err != nil {
		listing.ContentOmitted = true
		listing.Reason = "not_an_archive"
		text, encodeErr := jsonText(listing)
		if encodeErr != nil {
			return nil, encodeErr
		}
		return textResult(uri, "application/json", text), nil
	}

	entries := make([]artifactEntry, 0, len(zr.File))
	for _, f := range zr.File {
		if f.Mode().IsDir() || strings.HasSuffix(f.Name, "/") {
			continue
		}
		size := f.UncompressedSize64
		if size > math.MaxInt64 {
			size = math.MaxInt64
		}
		entries = append(entries, artifactEntry{
			Path:  strings.TrimPrefix(f.Name, "tree/"),
			Bytes: int64(size),
		})
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	listing.EntryCount = len(entries)
	if len(entries) > maxArtifactEntries {
		entries = entries[:maxArtifactEntries]
		listing.Truncated = true
	}
	listing.Entries = entries

	text, err := jsonText(listing)
	if err != nil {
		return nil, err
	}
	return textResult(uri, "application/json", text), nil
}

func (h *Handler) readArtifactFile(ctx context.Context, uri string, projection *ArtifactProjection,
	raw []byte, sizeBytes int64, deeplink string) (*mcp.ReadResourceResult, error) {
	art := projection.Artifact
	payload, payloadErr := artifactPayload(raw, art.RelPath)
	if payloadErr != nil {
		return artifactOmissionResult(uri, projection, sizeBytes, "unreadable", deeplink)
	}
	contentType := detectContentType(art.RelPath, payload)
	// A benign filename must not smuggle markup: the declared type, the extension-derived type and
	// the sniffed payload type are all evaluated before a single byte of source can be returned.
	if isHTMLMIMEType(art.Type) || isHTMLMIMEType(contentType) || isHTMLMIMEType(http.DetectContentType(payload)) {
		return artifactOmissionResult(uri, projection, sizeBytes, "html_preview_only", deeplink)
	}
	if !isTextualContent(payload) {
		return artifactOmissionResult(uri, projection, sizeBytes, "binary", deeplink)
	}

	secrets, secretErr := h.svc.MCPSensitiveValues(ctx, projection.RunID)
	if secretErr != nil {
		return nil, fmt.Errorf("artifact %q redaction unavailable: %w", art.ID, secretErr)
	}
	// Redaction runs before the byte ceiling: `[redacted]` is longer than the secret it replaces, so
	// capping first would let a payload grow past the frozen limit. Truncation is decided on the
	// source sample, because redaction can shrink a truncated payload back under the ceiling and a
	// silent partial answer would hide that the artifact continues past the read boundary. The cut
	// stays rune-aligned and the marker is charged inside the budget, so the emitted text never
	// exceeds the ceiling and a payload of exactly maxArtifactTextBytes is still returned verbatim.
	text := redact.New(secrets).Scrub(string(payload))
	if len(payload) > maxArtifactTextBytes || len(text) > maxArtifactTextBytes {
		text = text[:clampRuneCut(text, maxArtifactTextBytes-len(artifactTextTruncationMarker))] +
			artifactTextTruncationMarker
	}
	return textResult(uri, contentType, text), nil
}

// artifactOmissionResult renders the metadata-only answer used whenever artifact content must not
// leave the control plane.
func artifactOmissionResult(uri string, projection *ArtifactProjection, sizeBytes int64, reason, deeplink string) (*mcp.ReadResourceResult, error) {
	art := projection.Artifact
	text, err := jsonText(artifactOmission{
		RunID:          projection.RunID,
		NodeAddr:       projection.NodeAddr,
		ArtifactID:     art.ID,
		Name:           art.Name,
		RelPath:        art.RelPath,
		Type:           art.Type,
		SizeBytes:      sizeBytes,
		ContentOmitted: true,
		Reason:         reason,
		Deeplink:       deeplink,
	})
	if err != nil {
		return nil, err
	}
	return textResult(uri, "application/json", text), nil
}

// errArtifactPayloadUnreadable reports that a published artifact carries no usable payload entry.
// The caller must answer metadata-only: raw archive bytes are never a substitute for the payload,
// because an unvalidated blob would then reach MIME sniffing and could be emitted as text.
var errArtifactPayloadUnreadable = errors.New("artifact payload entry missing or invalid")

// artifactPayload extracts the single-file payload of a published artifact archive.
//
// Decompression is bounded to one byte past the text ceiling so a zip bomb cannot be inflated into
// memory and the caller can still tell "exactly at the cap" from "over the cap".
func artifactPayload(raw []byte, relPath string) ([]byte, error) {
	zr, err := openArtifactZip(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errArtifactPayloadUnreadable, err)
	}
	for _, f := range zr.File {
		if f.Name != "payload" || f.Mode().IsDir() {
			continue
		}
		return readArtifactPayloadEntry(f)
	}
	return nil, errArtifactPayloadUnreadable
}

func readArtifactPayloadEntry(f *zip.File) ([]byte, error) {
	rc, openErr := f.Open()
	if openErr != nil {
		return nil, fmt.Errorf("%w: %w", errArtifactPayloadUnreadable, openErr)
	}
	defer func() { _ = rc.Close() }()
	payload, readErr := io.ReadAll(io.LimitReader(rc, maxArtifactTextBytes+1))
	if readErr != nil {
		return nil, fmt.Errorf("%w: %w", errArtifactPayloadUnreadable, readErr)
	}
	return payload, nil
}

func openArtifactZip(raw []byte) (*zip.Reader, error) {
	if len(raw) < 4 || !bytes.Equal(raw[:4], []byte{'P', 'K', 0x03, 0x04}) {
		return nil, errors.New("not a zip archive")
	}
	return zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
}

func artifactBlobKey(art artifact.PublishedArtifact, runID, artifactID string) string {
	if key := strings.TrimSpace(art.BlobKey); key != "" {
		return key
	}
	return fmt.Sprintf("runs/%s/artifacts/%s.zip", runID, artifactID)
}

// isHTMLArtifact reports whether the artifact is agent-authored HTML that must only ever be
// rendered inside the ticketed dashboard preview sandbox. The declared type is checked first so a
// producer that labels an artifact `text/html` cannot dodge the guard by choosing a benign filename.
func isHTMLArtifact(art artifact.PublishedArtifact) bool {
	if isHTMLMIMEType(art.Type) {
		return true
	}
	return hasHTMLArtifactExtension(art.RelPath) || hasHTMLArtifactExtension(art.Name)
}

// hasHTMLArtifactExtension applies the same extension policy to the artifact path and its display
// name, so naming an artifact `report.htm` cannot dodge the guard `report.html` would hit.
func hasHTMLArtifactExtension(raw string) bool {
	candidate := strings.ToLower(strings.TrimSpace(raw))
	if candidate == "" {
		return false
	}
	switch filepath.Ext(candidate) {
	case ".html", ".htm", ".xhtml", ".svg":
		return true
	default:
		return false
	}
}

// isHTMLMIMEType reports whether a MIME declaration identifies script-capable markup. Parameters
// such as `charset=utf-8` are stripped so `text/html; charset=utf-8` is treated exactly like
// `text/html`, and the comparison is case- and whitespace-insensitive.
func isHTMLMIMEType(raw string) bool {
	ct := strings.ToLower(strings.TrimSpace(raw))
	if idx := strings.IndexByte(ct, ';'); idx >= 0 {
		ct = strings.TrimSpace(ct[:idx])
	}
	switch ct {
	case "text/html", "application/xhtml+xml", "image/svg+xml":
		return true
	default:
		return false
	}
}

func detectContentType(relPath string, payload []byte) string {
	if ext := path.Ext(relPath); ext != "" {
		if ct := mime.TypeByExtension(ext); ct != "" {
			return ct
		}
	}
	return http.DetectContentType(payload)
}

// isTextualContent rejects payloads with NUL bytes or invalid UTF-8 so binary artifacts never
// reach the client as mojibake.
//
// The payload is a bounded read sample, so a multibyte rune can be severed by the sample limit
// itself. That trailing fragment is a cut boundary, not evidence of malformed encoding, and is
// dropped before validation; a genuinely invalid sequence anywhere else still classifies as binary.
func isTextualContent(payload []byte) bool {
	sample := payload
	if len(sample) > 512 {
		sample = sample[:512]
	}
	if bytes.IndexByte(sample, 0) >= 0 {
		return false
	}
	return utf8.Valid(trimSeveredRune(payload))
}

// trimSeveredRune drops a trailing rune that the read sample cut in half. Only a valid, incomplete
// UTF-8 prefix is removed: an invalid leading byte or a truncated encoding that cannot be completed
// is left in place so utf8.Valid rejects it.
func trimSeveredRune(payload []byte) []byte {
	start := len(payload)
	for i := 1; i <= utf8.UTFMax && i <= len(payload); i++ {
		if utf8.RuneStart(payload[len(payload)-i]) {
			start = len(payload) - i
			break
		}
	}
	if start == len(payload) {
		// Empty payload, or a tail made only of continuation bytes: that is malformed, not a cut.
		return payload
	}
	tail := payload[start:]
	if utf8.FullRune(tail) {
		return payload
	}
	if !isIncompleteRunePrefix(tail) {
		return payload
	}
	return payload[:start]
}

// isIncompleteRunePrefix reports whether tail is a valid but unfinished UTF-8 sequence, so the only
// thing missing is the bytes the sample did not read.
func isIncompleteRunePrefix(tail []byte) bool {
	if len(tail) == 0 || len(tail) >= utf8.UTFMax {
		return false
	}
	var need int
	switch lead := tail[0]; {
	case lead >= 0xC2 && lead <= 0xDF:
		need = 2
	case lead >= 0xE0 && lead <= 0xEF:
		need = 3
	case lead >= 0xF0 && lead <= 0xF4:
		need = 4
	default:
		return false
	}
	if len(tail) >= need {
		return false
	}
	for _, cont := range tail[1:] {
		if cont < 0x80 || cont > 0xBF {
			return false
		}
	}
	if len(tail) > 1 {
		// Reject the prefix of an overlong, surrogate or out-of-range rune: those can never be
		// completed into valid UTF-8, so the bytes are malformed rather than merely truncated.
		switch lead := tail[0]; {
		case lead == 0xE0 && tail[1] < 0xA0:
			return false
		case lead == 0xED && tail[1] >= 0xA0:
			return false
		case lead == 0xF0 && tail[1] < 0x90:
			return false
		case lead == 0xF4 && tail[1] > 0x8F:
			return false
		}
	}
	return true
}

func runDeeplink(runID, nodeAddr string) string {
	if strings.TrimSpace(nodeAddr) == "" {
		return "/runs/" + url.PathEscape(runID)
	}
	return "/runs/" + url.PathEscape(runID) + "?node=" + url.QueryEscape(nodeAddr)
}
