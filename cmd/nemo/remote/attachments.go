package remote

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"nemo"
	"nemo/cmd/nemo/internal/pastemarker"
)

// Attachment sentinel errors.
var (
	ErrEmptyAttachment     = errors.New("attachment is empty")
	ErrInvalidAttachment   = errors.New("attachment must be valid UTF-8")
	ErrInvalidImage        = errors.New("attachment is not a supported image (webp, png, jpeg, gif, bmp)")
	ErrUnsupportedMedia    = errors.New("unsupported attachment media type")
	ErrAttachmentTooLarge  = errors.New("attachment too large")
	ErrAttachmentLimit     = errors.New("pending attachment limit reached")
	ErrAttachmentNotFound  = errors.New("attachment not found or expired")
	ErrTooManyAttachments  = errors.New("too many attachments")
	ErrDuplicateAttachment = errors.New("duplicate attachment id")
)

const attachmentStreamChunkBytes = 32 << 10

var supportedImageExts = map[string]string{
	"image/webp": "webp",
	"image/png":  "png",
	"image/jpeg": "jpg",
	"image/gif":  "gif",
	"image/bmp":  "bmp",
}

func isSupportedImageMediaType(mt string) bool {
	_, ok := supportedImageExts[mt]
	return ok
}

func isSupportedFileMediaType(mt string) bool {
	switch mt {
	case "application/octet-stream",
		"application/pdf",
		"application/zip",
		"application/gzip",
		"application/x-gzip",
		"application/msword",
		"application/vnd.ms-excel",
		"application/vnd.ms-powerpoint",
		"application/rtf",
		"application/epub+zip",
		"application/vnd.sqlite3",
		"application/x-sqlite3":
		return true
	}
	return strings.HasPrefix(mt, "application/vnd.openxmlformats-officedocument.") ||
		strings.HasPrefix(mt, "application/vnd.oasis.opendocument.")
}

var extMediaTypes = map[string]string{
	"pdf":     "application/pdf",
	"docx":    "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	"xlsx":    "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	"pptx":    "application/vnd.openxmlformats-officedocument.presentationml.presentation",
	"doc":     "application/msword",
	"xls":     "application/vnd.ms-excel",
	"ppt":     "application/vnd.ms-powerpoint",
	"odt":     "application/vnd.oasis.opendocument.text",
	"ods":     "application/vnd.oasis.opendocument.spreadsheet",
	"odp":     "application/vnd.oasis.opendocument.presentation",
	"epub":    "application/epub+zip",
	"parquet": "application/vnd.apache.parquet",
	"sqlite":  "application/vnd.sqlite3",
	"sqlite3": "application/vnd.sqlite3",
	"db":      "application/vnd.sqlite3",
}

func safeFileExt(name, fallback string) string {
	ext := strings.TrimPrefix(strings.ToLower(path.Ext(name)), ".")
	if ext == "" || len(ext) > 10 {
		return fallback
	}
	for i := 0; i < len(ext); i++ {
		c := ext[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')) {
			return fallback
		}
	}
	return ext
}

func detectFileMediaType(declared, name string, head []byte) string {
	if declared != "" && declared != "application/octet-stream" {
		return declared
	}
	if ext := safeFileExt(name, ""); ext != "" {
		if mt, ok := extMediaTypes[ext]; ok {
			return mt
		}
	}
	if len(head) > 0 {
		sniffed := http.DetectContentType(head)
		if semi := strings.IndexByte(sniffed, ';'); semi >= 0 {
			sniffed = strings.TrimSpace(sniffed[:semi])
		}
		if sniffed != "" && sniffed != "text/plain" {
			return sniffed
		}
	}
	return "application/octet-stream"
}

// AttachmentMeta is the wire representation returned by POST /attachments.
type AttachmentMeta struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	MediaType string `json:"media_type"`
	Name      string `json:"name,omitempty"`
	Lines     int    `json:"lines,omitempty"`
	Bytes     int    `json:"bytes"`
}

type storedAttachment struct {
	id        string
	kind      string
	mediaType string
	name      string
	path      string
	lines     int
	bytes     int
	createdAt time.Time
}

// attachmentStore owns uploaded text and image attachments for one Broker.
// Pending attachments live on disk in a private temp directory until deleted,
// expired by TTL, or consumed by a submitted turn. Consumed files remain
// readable up to maxRetainedBytes (pruning the oldest consumed files first,
// never the current turn's batch), and the whole directory is removed on close.
type attachmentStore struct {
	maxBytes         int
	maxImageBytes    int
	maxPending       int
	maxPendingBytes  int
	maxRetainedBytes int
	maxPerTurn       int
	ttl              time.Duration
	now              func() time.Time

	mu            sync.Mutex
	closed        bool
	dir           string
	nextSeq       int
	pending       map[string]*storedAttachment
	pendingBytes  int
	retained      []storedAttachment
	retainedBytes int
	inFlight      int
	inFlightBytes int
	inFlightWg    sync.WaitGroup
}

func newAttachmentStore(maxBytes, maxImageBytes, maxPending, maxPendingBytes, maxRetainedBytes, maxPerTurn int, ttl time.Duration) *attachmentStore {
	return &attachmentStore{
		maxBytes:         maxBytes,
		maxImageBytes:    maxImageBytes,
		maxPending:       maxPending,
		maxPendingBytes:  maxPendingBytes,
		maxRetainedBytes: maxRetainedBytes,
		maxPerTurn:       maxPerTurn,
		ttl:              ttl,
		now:              time.Now,
		pending:          make(map[string]*storedAttachment),
	}
}

func (s *attachmentStore) create(data []byte) (AttachmentMeta, error) {
	return s.createFromReader(context.Background(), bytes.NewReader(data), int64(len(data)), "text/plain", "")
}

// createFromReader streams a UTF-8 text, raster image, or general binary file
// attachment from r directly into a temp file while validating content
// incrementally and enforcing per-attachment and aggregate pending quotas.
// contentLength <= 0 indicates an unknown length (e.g. chunked body).
func (s *attachmentStore) createFromReader(ctx context.Context, r io.Reader, contentLength int64, mediaType, rawName string) (AttachmentMeta, error) {
	name := sanitizeAttachmentName(rawName)

	kind := AttachmentKindText
	maxSize := s.maxBytes
	fileExt := safeFileExt(name, "txt")
	filePrefix := "paste"

	switch {
	case mediaType == "" || mediaType == "text/plain":
		mediaType = "text/plain"
	case isSupportedImageMediaType(mediaType):
		kind = AttachmentKindImage
		maxSize = s.maxImageBytes
		fileExt = supportedImageExts[mediaType]
		filePrefix = "image"
	case isSupportedFileMediaType(mediaType):
		kind = AttachmentKindFile
		maxSize = s.maxBytes
		fileExt = safeFileExt(name, "bin")
		filePrefix = "file"
	default:
		return AttachmentMeta{}, ErrUnsupportedMedia
	}

	if contentLength == 0 {
		return AttachmentMeta{}, ErrEmptyAttachment
	}
	if contentLength > int64(maxSize) {
		return AttachmentMeta{}, ErrAttachmentTooLarge
	}

	var idBytes [16]byte
	if _, err := rand.Read(idBytes[:]); err != nil {
		return AttachmentMeta{}, fmt.Errorf("generate attachment id: %w", err)
	}
	id := hex.EncodeToString(idBytes[:])

	preReserve := 0
	if contentLength > 0 {
		preReserve = int(contentLength)
	}

	s.mu.Lock()
	expired := s.collectExpiredLocked(s.now())
	if s.closed {
		s.mu.Unlock()
		removeFiles(expired)
		return AttachmentMeta{}, ErrShuttingDown
	}
	if len(s.pending)+s.inFlight >= s.maxPending {
		s.mu.Unlock()
		removeFiles(expired)
		return AttachmentMeta{}, ErrAttachmentLimit
	}
	if preReserve > 0 {
		if s.pendingBytes+s.inFlightBytes+preReserve > s.maxPendingBytes {
			s.mu.Unlock()
			removeFiles(expired)
			return AttachmentMeta{}, ErrAttachmentLimit
		}
	} else if s.pendingBytes+s.inFlightBytes >= s.maxPendingBytes {
		s.mu.Unlock()
		removeFiles(expired)
		return AttachmentMeta{}, ErrAttachmentLimit
	}
	if s.dir == "" {
		dir, err := os.MkdirTemp("", "nemo-paste-")
		if err != nil {
			s.mu.Unlock()
			removeFiles(expired)
			return AttachmentMeta{}, err
		}
		s.dir = dir
	}
	s.nextSeq++
	filePath := filepath.Join(s.dir, fmt.Sprintf("%s-%d.%s", filePrefix, s.nextSeq, fileExt))
	s.inFlight++
	s.inFlightBytes += preReserve
	s.inFlightWg.Add(1)
	s.mu.Unlock()

	removeFiles(expired)

	reserved := preReserve
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(filePath)
			s.mu.Lock()
			s.inFlight--
			s.inFlightBytes -= reserved
			s.mu.Unlock()
			s.inFlightWg.Done()
		}
	}()

	f, err := os.OpenFile(filePath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return AttachmentMeta{}, err
	}

	var (
		buf           = make([]byte, attachmentStreamChunkBytes)
		carry         [utf8.UTFMax]byte
		carryLen      int
		head          [512]byte
		headLen       int
		imageVerified bool
		sniffedMedia  string
		total         int
		newlines      int
		streamErr     error
	)

	for {
		if err := ctx.Err(); err != nil {
			streamErr = err
			break
		}
		n, readErr := r.Read(buf)
		if n > 0 {
			if total+n > maxSize {
				streamErr = ErrAttachmentTooLarge
				break
			}
			// Reserve additional bytes beyond any upfront Content-Length reservation.
			if need := (total + n) - reserved; need > 0 {
				s.mu.Lock()
				if s.closed {
					s.mu.Unlock()
					streamErr = ErrShuttingDown
					break
				}
				if s.pendingBytes+s.inFlightBytes+need > s.maxPendingBytes {
					s.mu.Unlock()
					streamErr = ErrAttachmentLimit
					break
				}
				s.inFlightBytes += need
				reserved += need
				s.mu.Unlock()
			}

			chunk := buf[:n]
			switch kind {
			case AttachmentKindText:
				nextCarry, ok := validateUTF8Chunk(carry[:carryLen], chunk)
				if !ok {
					streamErr = ErrInvalidAttachment
					break
				}
				carryLen = copy(carry[:], nextCarry)
				newlines += bytes.Count(chunk, []byte{'\n'})
			case AttachmentKindImage:
				if !imageVerified {
					copied := copy(head[headLen:], chunk)
					headLen += copied
					if headLen >= len(head) {
						sniffedMedia = nemo.SniffImage(head[:headLen])
						if sniffedMedia == "" {
							streamErr = ErrInvalidImage
							break
						}
						imageVerified = true
					}
				}
			case AttachmentKindFile:
				if headLen < len(head) {
					headLen += copy(head[headLen:], chunk)
				}
			}
			if streamErr != nil {
				break
			}

			if _, wErr := f.Write(chunk); wErr != nil {
				streamErr = wErr
				break
			}
			total += n
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			var maxErr *http.MaxBytesError
			if errors.As(readErr, &maxErr) {
				streamErr = ErrAttachmentTooLarge
			} else {
				streamErr = readErr
			}
			break
		}
	}

	closeErr := f.Close()
	if streamErr != nil {
		return AttachmentMeta{}, streamErr
	}
	if closeErr != nil {
		return AttachmentMeta{}, closeErr
	}
	if err := ctx.Err(); err != nil {
		return AttachmentMeta{}, err
	}
	if total == 0 {
		return AttachmentMeta{}, ErrEmptyAttachment
	}

	lines := 0
	switch kind {
	case AttachmentKindText:
		if carryLen > 0 {
			return AttachmentMeta{}, ErrInvalidAttachment
		}
		lines = newlines + 1
	case AttachmentKindImage:
		if !imageVerified {
			sniffedMedia = nemo.SniffImage(head[:headLen])
			if sniffedMedia == "" {
				return AttachmentMeta{}, ErrInvalidImage
			}
		}
		mediaType = sniffedMedia
	case AttachmentKindFile:
		mediaType = detectFileMediaType(mediaType, name, head[:headLen])
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return AttachmentMeta{}, ErrShuttingDown
	}
	if err := ctx.Err(); err != nil {
		s.mu.Unlock()
		return AttachmentMeta{}, err
	}
	s.inFlight--
	s.inFlightBytes -= reserved
	s.pending[id] = &storedAttachment{
		id:        id,
		kind:      kind,
		mediaType: mediaType,
		name:      name,
		path:      filePath,
		lines:     lines,
		bytes:     total,
		createdAt: s.now(),
	}
	s.pendingBytes += total
	committed = true
	s.mu.Unlock()
	s.inFlightWg.Done()

	return AttachmentMeta{
		ID:        id,
		Kind:      kind,
		MediaType: mediaType,
		Name:      name,
		Lines:     lines,
		Bytes:     total,
	}, nil
}

// sanitizeAttachmentName extracts a safe display basename from an optional
// client-provided filename (used only for metadata/prompt markers, never in
// filesystem paths).
func sanitizeAttachmentName(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if unescaped, err := url.PathUnescape(raw); err == nil {
		raw = unescaped
	}
	// Strip both POSIX and Windows directory prefixes.
	raw = strings.ReplaceAll(raw, "\\", "/")
	raw = path.Base(raw)
	if raw == "." || raw == ".." || raw == "/" {
		return ""
	}
	var b strings.Builder
	count := 0
	for _, r := range raw {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) || r == '"' || r == '[' || r == ']' || r == '/' || r == '\\' {
			continue
		}
		b.WriteRune(r)
		count++
		if count >= 64 {
			break
		}
	}
	out := strings.TrimSpace(b.String())
	if out == "." || out == ".." {
		return ""
	}
	return out
}

// validateUTF8Chunk validates carry+chunk as UTF-8, returning any trailing
// incomplete multi-byte rune prefix (at most utf8.UTFMax-1 bytes) to carry into
// the next chunk.
func validateUTF8Chunk(carry, chunk []byte) ([]byte, bool) {
	if len(carry) > 0 {
		// Combine carry with up to utf8.UTFMax bytes from chunk to complete the
		// straddling rune cleanly without allocating for the whole chunk.
		take := min(len(chunk), utf8.UTFMax)
		var bridge [2 * utf8.UTFMax]byte
		bn := copy(bridge[:], carry)
		bn += copy(bridge[bn:], chunk[:take])
		r, size := utf8.DecodeRune(bridge[:bn])
		if r == utf8.RuneError && size == 1 {
			if !utf8.FullRune(bridge[:bn]) {
				// Still an incomplete rune (chunk was very short).
				return bridge[:bn], true
			}
			return nil, false
		}
		// Advance past the completed rune into chunk.
		chunk = chunk[size-len(carry):]
	}

	if len(chunk) == 0 {
		return nil, true
	}

	// Check if chunk ends with an incomplete multi-byte UTF-8 sequence.
	tailStart := len(chunk)
	limit := max(0, len(chunk)-utf8.UTFMax+1)
	for i := len(chunk) - 1; i >= limit; i-- {
		if utf8.RuneStart(chunk[i]) {
			if !utf8.FullRune(chunk[i:]) {
				tailStart = i
			}
			break
		}
	}

	if !utf8.Valid(chunk[:tailStart]) {
		return nil, false
	}
	if tailStart < len(chunk) {
		return chunk[tailStart:], true
	}
	return nil, true
}

func (s *attachmentStore) delete(id string) error {
	s.mu.Lock()
	expired := s.collectExpiredLocked(s.now())
	if s.closed {
		s.mu.Unlock()
		removeFiles(expired)
		return ErrShuttingDown
	}
	att, ok := s.pending[id]
	if !ok {
		s.mu.Unlock()
		removeFiles(expired)
		return ErrAttachmentNotFound
	}
	delete(s.pending, id)
	s.pendingBytes -= att.bytes
	filePath := att.path
	s.mu.Unlock()

	removeFiles(expired)
	_ = os.Remove(filePath)
	return nil
}

// consume atomically validates and removes all ids from pending, returning
// their descriptors in the requested order. On any error, nothing is consumed.
// Older consumed files are pruned FIFO when retained bytes exceed
// maxRetainedBytes (files in the newly consumed batch are never pruned).
func (s *attachmentStore) consume(ids []string) ([]storedAttachment, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	if len(ids) > s.maxPerTurn {
		return nil, ErrTooManyAttachments
	}

	s.mu.Lock()
	expired := s.collectExpiredLocked(s.now())
	if s.closed {
		s.mu.Unlock()
		removeFiles(expired)
		return nil, ErrShuttingDown
	}

	seen := make(map[string]struct{}, len(ids))
	out := make([]storedAttachment, len(ids))
	for i, id := range ids {
		if id == "" {
			s.mu.Unlock()
			removeFiles(expired)
			return nil, ErrAttachmentNotFound
		}
		if _, dup := seen[id]; dup {
			s.mu.Unlock()
			removeFiles(expired)
			return nil, ErrDuplicateAttachment
		}
		att, ok := s.pending[id]
		if !ok {
			s.mu.Unlock()
			removeFiles(expired)
			return nil, ErrAttachmentNotFound
		}
		seen[id] = struct{}{}
		out[i] = *att
	}

	for _, id := range ids {
		att := s.pending[id]
		delete(s.pending, id)
		s.pendingBytes -= att.bytes
		s.retained = append(s.retained, *att)
		s.retainedBytes += att.bytes
	}

	var evicted []string
	if s.maxRetainedBytes > 0 {
		evictable := len(s.retained) - len(out)
		drop := 0
		for drop < evictable && s.retainedBytes > s.maxRetainedBytes {
			evicted = append(evicted, s.retained[drop].path)
			s.retainedBytes -= s.retained[drop].bytes
			s.retained[drop] = storedAttachment{}
			drop++
		}
		if drop > 0 {
			s.retained = append([]storedAttachment(nil), s.retained[drop:]...)
		}
	}
	s.mu.Unlock()

	removeFiles(expired)
	removeFiles(evicted)
	return out, nil
}

func (s *attachmentStore) sweepExpired() {
	s.mu.Lock()
	expired := s.collectExpiredLocked(s.now())
	s.mu.Unlock()
	removeFiles(expired)
}

func (s *attachmentStore) collectExpiredLocked(now time.Time) []string {
	if s.ttl <= 0 || len(s.pending) == 0 {
		return nil
	}
	var paths []string
	for id, att := range s.pending {
		if now.Sub(att.createdAt) >= s.ttl {
			delete(s.pending, id)
			s.pendingBytes -= att.bytes
			paths = append(paths, att.path)
		}
	}
	return paths
}

func (s *attachmentStore) close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.pending = nil
	s.pendingBytes = 0
	s.retained = nil
	s.retainedBytes = 0
	dir := s.dir
	s.dir = ""
	s.mu.Unlock()

	// Wait for any in-flight stream write to finish before deleting the directory.
	s.inFlightWg.Wait()
	if dir != "" {
		_ = os.RemoveAll(dir)
	}
}

func removeFiles(paths []string) {
	for _, p := range paths {
		_ = os.Remove(p)
	}
}

func formatPromptWithAttachments(prompt string, atts []storedAttachment) string {
	if len(atts) == 0 {
		return prompt
	}
	markers := make([]string, len(atts))
	for i, a := range atts {
		switch a.kind {
		case AttachmentKindImage:
			if a.name != "" {
				markers[i] = fmt.Sprintf("[attached image %q saved to %s (%s, %d bytes); read it with the read tool]",
					a.name, a.path, a.mediaType, a.bytes)
			} else {
				markers[i] = fmt.Sprintf("[attached image saved to %s (%s, %d bytes); read it with the read tool]",
					a.path, a.mediaType, a.bytes)
			}
		case AttachmentKindFile:
			if a.name != "" {
				markers[i] = fmt.Sprintf("[attached file %q saved to %s (%s, %d bytes); inspect it with your tools]",
					a.name, a.path, a.mediaType, a.bytes)
			} else {
				markers[i] = fmt.Sprintf("[attached file saved to %s (%s, %d bytes); inspect it with your tools]",
					a.path, a.mediaType, a.bytes)
			}
		default:
			if a.name != "" {
				markers[i] = fmt.Sprintf("[attached file %q saved to %s (%d lines, %d bytes); read it with the read tool]",
					a.name, a.path, a.lines, a.bytes)
			} else {
				markers[i] = pastemarker.Format(a.path, a.lines, a.bytes)
			}
		}
	}
	if strings.TrimSpace(prompt) == "" {
		return strings.Join(markers, "\n")
	}
	return strings.TrimRight(prompt, "\r\n") + "\n\n" + strings.Join(markers, "\n")
}
