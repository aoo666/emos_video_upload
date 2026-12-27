package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	tokenLifetime        = 6 * time.Hour
	googleChunkMultiple  = int64(256 << 10)
	defaultMultipartPart = int64(100 << 20)
)

type videoUploader interface {
	Upload(context.Context, TaskRecord, *os.File, int64, UploadTokenResponse) error
}

type googleDriveUploader struct{ server *Server }

func (u googleDriveUploader) Upload(ctx context.Context, task TaskRecord, file *os.File, total int64, token UploadTokenResponse) error {
	return u.server.uploadGoogleDrive(ctx, task, file, total, token)
}

type r2MultipartUploader struct{ server *Server }

func (u r2MultipartUploader) Upload(ctx context.Context, task TaskRecord, file *os.File, total int64, token UploadTokenResponse) error {
	return u.server.uploadR2Multipart(ctx, task, file, total, token)
}

func (s *Server) runVideoTask(ctx context.Context, task TaskRecord) error {
	path, info, err := s.resolveVideoFile(task.Path)
	if err != nil {
		return err
	}
	if info.Size() != task.FileSize || info.ModTime().UnixNano() != task.FileMtimeNS {
		return errors.New("video file changed after ffprobe; analyze it again")
	}
	metadata, err := taskMetadata(task)
	if err != nil {
		return err
	}
	if err := s.tasks.UpdateProgress(task.ID, "准备恢复", maxFloat(task.Progress, 3), task.UploadedBytes, info.Size()); err != nil {
		return err
	}
	fileType, err := detectMIME(path)
	if err != nil {
		return err
	}
	if err := s.tasks.UpdateProgress(task.ID, "获取上传凭证", maxFloat(task.Progress, 8), task.UploadedBytes, info.Size()); err != nil {
		return err
	}
	token, tokenRecord, err := s.getUploadToken(ctx, task, fileType)
	if err != nil {
		return err
	}
	cacheKey := tokenRecord.CacheKey
	if tokenRecord.Completed {
		// A previous attempt already saved this upload on EMOS; only the
		// local bookkeeping failed. Do not upload or save again.
		return s.tasks.SetFileResult(task.ID, token.FileID, tokenRecord.MediaID)
	}
	if err := s.tasks.UpdateProgress(task.ID, "上传文件", maxFloat(task.Progress, 10), task.UploadedBytes, info.Size()); err != nil {
		return err
	}
	file, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open video file: %w", err)
	}
	defer file.Close()

	var uploader videoUploader
	switch task.Storage {
	case "google_drive":
		uploader = googleDriveUploader{s}
	case "zn_r2_upload":
		uploader = r2MultipartUploader{s}
	default:
		return fmt.Errorf("unsupported file storage %q", task.Storage)
	}
	err = uploader.Upload(ctx, task, file, info.Size(), token)
	if err != nil {
		return err
	}
	if err := s.tasks.UpdateProgress(task.ID, "保存上传结果", 97, info.Size(), info.Size()); err != nil {
		return err
	}
	if tokenRecord.SaveAttempted {
		// A previous SaveVideo call may have succeeded even though we never
		// saw the response. Check EMOS first so retrying does not create a
		// duplicate entry.
		mediaID, found, err := s.findSavedMedia(ctx, task)
		if err != nil {
			return fmt.Errorf("check whether the previous save succeeded: %w", err)
		}
		if found {
			if err := s.db.CompleteUploadToken(ctx, cacheKey, mediaID); err != nil {
				return err
			}
			return s.tasks.SetFileResult(task.ID, token.FileID, mediaID)
		}
	}
	if err := s.db.MarkSaveAttempted(ctx, cacheKey); err != nil {
		return err
	}
	saveResult, err := s.emos.SaveVideo(ctx, task.ItemType, task.ItemID, token.FileID, metadata)
	if err != nil {
		return err
	}
	if err := s.db.CompleteUploadToken(ctx, cacheKey, saveResult.MediaID); err != nil {
		return err
	}
	if err := s.tasks.SetFileResult(task.ID, token.FileID, saveResult.MediaID); err != nil {
		return err
	}
	return nil
}

// findSavedMedia looks for a self-uploaded media with the same file size on
// the target item, indicating an earlier SaveVideo already went through.
func (s *Server) findSavedMedia(ctx context.Context, task TaskRecord) (string, bool, error) {
	base, err := s.emos.GetVideoBase(ctx, task.ItemType, task.ItemID)
	if err != nil {
		return "", false, err
	}
	mediaID, found := matchSavedMedia(base.VideoMedias, task.FileSize)
	return mediaID, found, nil
}

func matchSavedMedia(medias []VideoMedia, fileSize int64) (string, bool) {
	for _, media := range medias {
		if media.IsSelfUpload && media.MediaFileSize == fileSize {
			return media.MediaID, true
		}
	}
	return "", false
}

func (s *Server) getUploadToken(ctx context.Context, task TaskRecord, fileType string) (UploadTokenResponse, UploadTokenRecord, error) {
	cacheKey := uploadCacheKey(
		task.Path, task.FileSize, task.FileMtimeNS,
		task.ItemType, task.ItemID, task.SeasonNumber, task.EpisodeNumber, task.Storage, task.ID,
	)
	previousSaveAttempted := false
	if cached, err := s.db.GetUploadToken(ctx, cacheKey); err == nil {
		previousSaveAttempted = cached.SaveAttempted && !cached.Completed
		var response UploadTokenResponse
		if json.Unmarshal([]byte(cached.RawJSON), &response) == nil &&
			strings.TrimSpace(response.FileID) != "" &&
			(cached.Completed || cached.MultipartCompleted || time.Now().Before(cached.ExpiresAt)) {
			return response, cached, nil
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return UploadTokenResponse{}, UploadTokenRecord{CacheKey: cacheKey}, err
	}
	response, err := s.emos.GetUploadToken(ctx, task.FileName, fileType, task.FileSize, task.Storage)
	if err != nil {
		return UploadTokenResponse{}, UploadTokenRecord{CacheKey: cacheKey}, err
	}
	raw, err := encodeJSON(response)
	if err != nil {
		return UploadTokenResponse{}, UploadTokenRecord{CacheKey: cacheKey}, err
	}
	uploadURL := ""
	switch response.Type {
	case "google_drive":
		var data GoogleDriveTokenData
		if err := json.Unmarshal(response.Data, &data); err != nil || strings.TrimSpace(data.UploadURL) == "" {
			return UploadTokenResponse{}, UploadTokenRecord{CacheKey: cacheKey}, errors.New("google_drive upload_url is missing")
		}
		uploadURL = data.UploadURL
	case "multipart":
		var data MultipartTokenData
		if err := json.Unmarshal(response.Data, &data); err != nil {
			return UploadTokenResponse{}, UploadTokenRecord{CacheKey: cacheKey}, fmt.Errorf("decode multipart token: %w", err)
		}
	default:
		return UploadTokenResponse{}, UploadTokenRecord{CacheKey: cacheKey}, fmt.Errorf("unsupported upload token type %q", response.Type)
	}
	record := UploadTokenRecord{
		CacheKey: cacheKey, Path: task.Path, FileSize: task.FileSize, Storage: task.Storage,
		FileMtimeNS: task.FileMtimeNS,
		TokenType:   response.Type, FileID: response.FileID, UploadURL: uploadURL, RawJSON: raw,
		ExpiresAt: time.Now().Add(tokenLifetime),
		// Carry the flag over token refreshes: an earlier save may already
		// have created the media entry under the old file ID.
		SaveAttempted: previousSaveAttempted,
	}
	if err := s.db.SaveUploadToken(ctx, record); err != nil {
		return UploadTokenResponse{}, UploadTokenRecord{CacheKey: cacheKey}, err
	}
	return response, record, nil
}

func (s *Server) uploadGoogleDrive(ctx context.Context, task TaskRecord, file *os.File, total int64, token UploadTokenResponse) error {
	var data GoogleDriveTokenData
	if err := json.Unmarshal(token.Data, &data); err != nil {
		return fmt.Errorf("decode google_drive token: %w", err)
	}
	chunkSize := s.cfg.UploadChunkSizeBytes - (s.cfg.UploadChunkSizeBytes % googleChunkMultiple)
	if chunkSize < 5<<20 {
		chunkSize = 5 << 20
	}
	offset, completed, err := queryGoogleOffset(ctx, s.uploadClient, data.UploadURL, total)
	if err != nil {
		return err
	}
	if completed {
		return s.tasks.UpdateProgress(task.ID, "上传文件", 95, total, total)
	}
	for offset < total {
		length := chunkSize
		if remaining := total - offset; remaining < length {
			length = remaining
		}
		end := offset + length - 1
		var lastErr error
		for attempt := 1; attempt <= s.cfg.UploadRetryMax; attempt++ {
			if err := s.tasks.UpdateProgress(task.ID, "上传文件", uploadProgress(offset, total), offset, total); err != nil {
				return err
			}
			reader := newProgressReader(io.NewSectionReader(file, offset, length), func(done int64) {
				absolute := offset + done
				_ = s.tasks.UpdateProgress(task.ID, "上传文件", uploadProgress(absolute, total), absolute, total)
			})
			request, err := http.NewRequestWithContext(ctx, http.MethodPut, data.UploadURL, reader)
			if err != nil {
				return err
			}
			request.ContentLength = length
			request.Header.Set("Content-Type", "application/octet-stream")
			request.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", offset, end, total))
			response, err := s.uploadClient.Do(request)
			if err != nil {
				lastErr = err
			} else {
				io.Copy(io.Discard, response.Body)
				response.Body.Close()
				switch response.StatusCode {
				case http.StatusPermanentRedirect:
					acknowledged := end
					if rangeValue := response.Header.Get("Range"); rangeValue != "" {
						if parsed, parseErr := parseGoogleRange(rangeValue); parseErr == nil {
							acknowledged = parsed
						}
					}
					offset = acknowledged + 1
					lastErr = nil
					attempt = s.cfg.UploadRetryMax
				case http.StatusOK, http.StatusCreated:
					offset = end + 1
					lastErr = nil
					attempt = s.cfg.UploadRetryMax
				default:
					lastErr = fmt.Errorf("google upload returned HTTP %d", response.StatusCode)
				}
			}
			if lastErr == nil {
				break
			}
			if attempt < s.cfg.UploadRetryMax {
				if err := waitRetry(ctx, attempt); err != nil {
					return err
				}
			}
		}
		if lastErr != nil {
			return lastErr
		}
	}
	return s.tasks.UpdateProgress(task.ID, "上传文件", 95, total, total)
}

func queryGoogleOffset(ctx context.Context, client *http.Client, uploadURL string, total int64) (int64, bool, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPut, uploadURL, nil)
	if err != nil {
		return 0, false, err
	}
	request.ContentLength = 0
	request.Header.Set("Content-Length", "0")
	request.Header.Set("Content-Range", fmt.Sprintf("bytes */%d", total))
	response, err := client.Do(request)
	if err != nil {
		return 0, false, err
	}
	defer response.Body.Close()
	io.Copy(io.Discard, response.Body)
	switch response.StatusCode {
	case http.StatusPermanentRedirect:
		rangeValue := response.Header.Get("Range")
		if rangeValue == "" {
			return 0, false, nil
		}
		offset, err := parseGoogleRange(rangeValue)
		return offset + 1, false, err
	case http.StatusOK, http.StatusCreated:
		return total, true, nil
	default:
		return 0, false, fmt.Errorf("query google upload offset returned HTTP %d", response.StatusCode)
	}
}

func parseGoogleRange(value string) (int64, error) {
	value = strings.TrimSpace(value)
	if !strings.HasPrefix(value, "bytes=") {
		return 0, errors.New("invalid google upload Range")
	}
	parts := strings.Split(strings.TrimPrefix(value, "bytes="), "-")
	if len(parts) != 2 {
		return 0, errors.New("invalid google upload Range")
	}
	return strconv.ParseInt(parts[1], 10, 64)
}

func (s *Server) uploadR2Multipart(ctx context.Context, task TaskRecord, file *os.File, total int64, token UploadTokenResponse) error {
	var data MultipartTokenData
	if err := json.Unmarshal(token.Data, &data); err != nil {
		return fmt.Errorf("decode multipart token: %w", err)
	}
	cacheKey := uploadCacheKey(
		task.Path, task.FileSize, task.FileMtimeNS,
		task.ItemType, task.ItemID, task.SeasonNumber, task.EpisodeNumber, task.Storage, task.ID,
	)
	cached, err := s.db.GetUploadToken(ctx, cacheKey)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		cached = UploadTokenRecord{}
	}
	if cached.MultipartCompleted {
		return s.tasks.UpdateProgress(task.ID, "合并分片", 94, total, total)
	}

	// Once an upload has started, its part size is fixed: completed parts were
	// uploaded with that size, so a later config change must not alter it.
	partSize, partCount := resolvePartSize(s.cfg.UploadChunkSizeBytes, total, data.MultipartSize.Min, data.MultipartSize.Max, cached.PartSize)
	if partCount > maxMultipartParts {
		return fmt.Errorf("multipart file requires %d parts; maximum is %d", partCount, maxMultipartParts)
	}

	cachedParts := decodeMultipartParts(cached.MultipartPartsJSON)
	if cached.PartSize == 0 && len(cachedParts) > 0 {
		// Legacy record without a stored part size: the completed parts may
		// not match the current size, so re-upload them (same part numbers
		// overwrite the old ones) instead of risking a corrupt merge.
		cachedParts = nil
	}
	parts := make([]MultipartPart, partCount)
	var uploaded atomic.Int64
	for _, part := range cachedParts {
		index := part.Number - 1
		if index < 0 || index >= partCount || parts[index].ETag != "" || strings.TrimSpace(part.ETag) == "" {
			continue
		}
		parts[index] = part
		uploaded.Add(multipartPartLength(index, partSize, total))
	}
	if completed := uploaded.Load(); completed > 0 {
		if err := s.tasks.UpdateProgress(task.ID, "上传分片", uploadProgress(completed, total), completed, total); err != nil {
			return err
		}
	}

	var presigns []MultipartPresign
	if cached.PresignsJSON != "" {
		_ = json.Unmarshal([]byte(cached.PresignsJSON), &presigns)
	}
	presignsUsable := validatePresigns(presigns, partCount) == nil &&
		!cached.PresignsExpiresAt.IsZero() &&
		time.Now().Add(time.Minute).Before(cached.PresignsExpiresAt)
	fetchPresigns := func() error {
		fetched, err := s.emos.GetMultipartPresigns(ctx, token.FileID, partCount)
		if err != nil {
			return err
		}
		sort.Slice(fetched, func(i, j int) bool { return fetched[i].Number < fetched[j].Number })
		if err := validatePresigns(fetched, partCount); err != nil {
			return err
		}
		raw, err := encodeJSON(fetched)
		if err != nil {
			return err
		}
		if err := s.db.SaveMultipartPresigns(ctx, cacheKey, raw, partSize, presignExpiry(fetched, time.Now())); err != nil {
			return err
		}
		presigns = fetched
		return nil
	}

	pendingParts := func() int {
		pending := 0
		for _, part := range parts {
			if part.ETag == "" {
				pending++
			}
		}
		return pending
	}

	// One refresh round: if presigned URLs turn out to be expired (HTTP 403),
	// fetch fresh ones and retry the remaining parts instead of failing.
	for round := 0; pendingParts() > 0; round++ {
		if round == 0 && presignsUsable {
			sort.Slice(presigns, func(i, j int) bool { return presigns[i].Number < presigns[j].Number })
		} else if err := fetchPresigns(); err != nil {
			return err
		}
		err := s.uploadPendingParts(ctx, task, file, total, partSize, presigns, parts, cacheKey, &uploaded)
		if err == nil {
			break
		}
		if round == 0 && isForbidden(err) && ctx.Err() == nil {
			_ = s.db.ExpireMultipartPresigns(ctx, cacheKey)
			continue
		}
		return err
	}

	for index, part := range parts {
		if part.ETag == "" {
			return fmt.Errorf("multipart part %d is incomplete", index+1)
		}
	}
	sort.Slice(parts, func(i, j int) bool { return parts[i].Number < parts[j].Number })
	if err := s.tasks.UpdateProgress(task.ID, "合并分片", 94, total, total); err != nil {
		return err
	}
	if err := s.emos.CompleteMultipart(ctx, token.FileID, parts); err != nil {
		return err
	}
	return s.db.MarkMultipartCompleted(ctx, cacheKey)
}

const maxMultipartParts = 1000

// resolvePartSize picks the part size for a multipart upload. A size stored
// from an earlier attempt wins so resumed uploads stay consistent; otherwise
// the configured size is clamped to the server limits and grown when needed
// to stay within the part-count limit.
func resolvePartSize(configured, total, minSize, maxSize, cachedPartSize int64) (int64, int) {
	if cachedPartSize > 0 {
		return cachedPartSize, partCountFor(total, cachedPartSize)
	}
	partSize := configured
	if partSize <= 0 {
		partSize = defaultMultipartPart
	}
	if minSize > 0 && partSize < minSize {
		partSize = minSize
	}
	if maxSize > 0 && partSize > maxSize {
		partSize = maxSize
	}
	if partSize <= 0 {
		partSize = defaultMultipartPart
	}
	if partCountFor(total, partSize) > maxMultipartParts {
		partSize = (total + maxMultipartParts - 1) / maxMultipartParts
	}
	return partSize, partCountFor(total, partSize)
}

func partCountFor(total, partSize int64) int {
	count := int((total + partSize - 1) / partSize)
	if count < 1 {
		count = 1
	}
	return count
}

func validatePresigns(presigns []MultipartPresign, partCount int) error {
	if len(presigns) != partCount {
		return fmt.Errorf("expected %d presigns, got %d", partCount, len(presigns))
	}
	seen := make(map[int]bool, partCount)
	for _, part := range presigns {
		if part.Number < 1 || part.Number > partCount || seen[part.Number] {
			return fmt.Errorf("invalid presign part number %d", part.Number)
		}
		if strings.TrimSpace(part.UploadURL) == "" {
			return fmt.Errorf("presign for part %d has no upload URL", part.Number)
		}
		seen[part.Number] = true
	}
	return nil
}

// presignExpiry estimates when presigned URLs stop working. S3-style URLs
// carry X-Amz-Expires (seconds from signing); without it, assume a
// conservative lifetime so stale URLs get refreshed on resume.
func presignExpiry(presigns []MultipartPresign, fetchedAt time.Time) time.Time {
	for _, part := range presigns {
		parsed, err := url.Parse(part.UploadURL)
		if err != nil {
			continue
		}
		if seconds, err := strconv.ParseInt(parsed.Query().Get("X-Amz-Expires"), 10, 64); err == nil && seconds > 0 {
			return fetchedAt.Add(time.Duration(seconds)*time.Second - 2*time.Minute)
		}
	}
	return fetchedAt.Add(50 * time.Minute)
}

func (s *Server) uploadPendingParts(ctx context.Context, task TaskRecord, file *os.File, total, partSize int64, presigns []MultipartPresign, parts []MultipartPart, cacheKey string, uploaded *atomic.Int64) error {
	pending := 0
	for _, part := range parts {
		if part.ETag == "" {
			pending++
		}
	}
	uploadCtx, cancelUploads := context.WithCancel(ctx)
	defer cancelUploads()
	jobs := make(chan int)
	errCh := make(chan error, 1)
	var partsMu sync.Mutex
	var wg sync.WaitGroup
	workers := s.cfg.UploadConcurrency
	if workers > pending {
		workers = pending
	}
	for worker := 0; worker < workers; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for index := range jobs {
				part := presigns[index]
				offset := int64(index) * partSize
				length := multipartPartLength(index, partSize, total)
				etag, uploadErr := uploadMultipartPart(uploadCtx, s.uploadClient, part.UploadURL, file, offset, length, s.cfg.UploadRetryMax, func(delta int64) {
					current := uploaded.Add(delta)
					_ = s.tasks.UpdateProgress(task.ID, "上传分片", uploadProgress(current, total), current, total)
				})
				if uploadErr != nil {
					select {
					case errCh <- fmt.Errorf("multipart part %d: %w", part.Number, uploadErr):
					default:
					}
					cancelUploads()
					continue
				}
				partsMu.Lock()
				parts[index] = MultipartPart{Number: part.Number, ETag: etag}
				raw, encodeErr := encodeCompletedMultipartParts(parts)
				if encodeErr == nil {
					encodeErr = s.db.SaveMultipartParts(ctx, cacheKey, raw)
				}
				partsMu.Unlock()
				if encodeErr != nil {
					select {
					case errCh <- fmt.Errorf("save multipart part %d: %w", part.Number, encodeErr):
					default:
					}
					cancelUploads()
				}
			}
		}()
	}
	for index := range presigns {
		if parts[index].ETag != "" {
			continue
		}
		select {
		case jobs <- index:
		case <-uploadCtx.Done():
			close(jobs)
			wg.Wait()
			select {
			case err := <-errCh:
				return err
			default:
			}
			if err := uploadCtx.Err(); err != nil {
				return err
			}
			return ctx.Err()
		case err := <-errCh:
			cancelUploads()
			close(jobs)
			wg.Wait()
			return err
		}
	}
	close(jobs)
	wg.Wait()
	select {
	case err := <-errCh:
		return err
	default:
		return nil
	}
}

type httpStatusError struct {
	status  int
	message string
}

func (e *httpStatusError) Error() string { return e.message }

func isForbidden(err error) bool {
	var statusErr *httpStatusError
	return errors.As(err, &statusErr) && statusErr.status == http.StatusForbidden
}

func multipartPartLength(index int, partSize, total int64) int64 {
	offset := int64(index) * partSize
	length := partSize
	if remaining := total - offset; remaining < length {
		length = remaining
	}
	if length < 0 {
		return 0
	}
	return length
}

func decodeMultipartParts(raw string) []MultipartPart {
	var parts []MultipartPart
	if strings.TrimSpace(raw) == "" || json.Unmarshal([]byte(raw), &parts) != nil {
		return nil
	}
	return parts
}

func encodeCompletedMultipartParts(parts []MultipartPart) (string, error) {
	completed := make([]MultipartPart, 0, len(parts))
	for _, part := range parts {
		if part.Number > 0 && strings.TrimSpace(part.ETag) != "" {
			completed = append(completed, part)
		}
	}
	sort.Slice(completed, func(i, j int) bool { return completed[i].Number < completed[j].Number })
	return encodeJSON(completed)
}

func uploadMultipartPart(ctx context.Context, client *http.Client, uploadURL string, file *os.File, offset, length int64, retries int, onProgress func(int64)) (string, error) {
	var lastErr error
	for attempt := 1; attempt <= retries; attempt++ {
		var reported int64
		reader := newProgressReader(io.NewSectionReader(file, offset, length), func(done int64) {
			if onProgress != nil {
				delta := done - reported
				reported = done
				if delta > 0 {
					onProgress(delta)
				}
			}
		})
		request, err := http.NewRequestWithContext(ctx, http.MethodPut, uploadURL, reader)
		if err != nil {
			return "", err
		}
		request.ContentLength = length
		response, err := client.Do(request)
		if err == nil {
			io.Copy(io.Discard, response.Body)
			response.Body.Close()
			if response.StatusCode >= 200 && response.StatusCode < 300 {
				etag := strings.TrimSpace(response.Header.Get("ETag"))
				if etag == "" {
					etag = strings.TrimSpace(response.Header.Get("Etag"))
				}
				if etag == "" {
					return "", errors.New("multipart response did not contain ETag")
				}
				return etag, nil
			}
			lastErr = &httpStatusError{status: response.StatusCode, message: fmt.Sprintf("multipart upload returned HTTP %d", response.StatusCode)}
		} else {
			lastErr = err
		}
		if lastErr != nil && reported > 0 && onProgress != nil {
			onProgress(-reported)
		}
		if attempt < retries {
			if err := waitRetry(ctx, attempt); err != nil {
				return "", err
			}
		}
	}
	return "", lastErr
}

type progressReader struct {
	reader    io.Reader
	callback  func(int64)
	read      int64
	lastEvent time.Time
	mu        sync.Mutex
}

func newProgressReader(reader io.Reader, callback func(int64)) *progressReader {
	return &progressReader{reader: reader, callback: callback}
}

func (r *progressReader) Read(buffer []byte) (int, error) {
	count, err := r.reader.Read(buffer)
	if count > 0 {
		r.mu.Lock()
		r.read += int64(count)
		shouldNotify := time.Since(r.lastEvent) >= 250*time.Millisecond || err == io.EOF
		read := r.read
		if shouldNotify {
			r.lastEvent = time.Now()
		}
		r.mu.Unlock()
		if shouldNotify && r.callback != nil {
			r.callback(read)
		}
	}
	return count, err
}

func detectMIME(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	buffer := make([]byte, 512)
	count, err := file.Read(buffer)
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	detected := strings.TrimSpace(http.DetectContentType(buffer[:count]))
	if detected != "" && detected != "application/octet-stream" {
		if mediaType, _, ok := strings.Cut(detected, ";"); ok {
			detected = strings.TrimSpace(mediaType)
		}
		return detected, nil
	}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mkv":
		return "video/x-matroska", nil
	default:
		if mediaType := mime.TypeByExtension(strings.ToLower(filepath.Ext(path))); strings.HasPrefix(mediaType, "video/") {
			return mediaType, nil
		}
		return "video/octet-stream", nil
	}
}

func uploadProgress(uploaded, total int64) float64 {
	if total <= 0 {
		return 10
	}
	return 10 + 85*(float64(uploaded)/float64(total))
}

func waitRetry(ctx context.Context, attempt int) error {
	timer := time.NewTimer(retryDelay(attempt))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
