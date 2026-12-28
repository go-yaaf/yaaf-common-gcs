package gcsfilestore

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

type mockObject struct {
	bucket      string
	name        string
	data        []byte
	contentType string
	generation  int64
	chunked     bool
}

type mockGCSServer struct {
	server *httptest.Server

	mu       sync.RWMutex
	objects  map[string]mockObject // key: bucket + "\x00" + name
	pending  map[string]string     // uploadID -> bucket + "\x00" + name
	failHook func(r *http.Request) (int, string)
	nextGen  atomic.Int64
}

func newMockGCSServer(t *testing.T) *mockGCSServer {
	t.Helper()
	m := &mockGCSServer{
		objects: make(map[string]mockObject),
		pending: make(map[string]string),
	}
	m.server = httptest.NewServer(http.HandlerFunc(m.serveHTTP))
	t.Cleanup(m.server.Close)
	t.Setenv("STORAGE_EMULATOR_HOST", m.server.Listener.Addr().String())
	return m
}

func (m *mockGCSServer) putObject(bucket, name string, data []byte) {
	cp := make([]byte, len(data))
	copy(cp, data)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objects[objectKey(bucket, name)] = mockObject{
		bucket:      bucket,
		name:        name,
		data:        cp,
		contentType: "application/octet-stream",
		generation:  m.nextGen.Add(1),
	}
}

func (m *mockGCSServer) putChunkedObject(bucket, name string, data []byte) {
	cp := make([]byte, len(data))
	copy(cp, data)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objects[objectKey(bucket, name)] = mockObject{
		bucket:      bucket,
		name:        name,
		data:        cp,
		contentType: "application/octet-stream",
		generation:  m.nextGen.Add(1),
		chunked:     true,
	}
}

func (m *mockGCSServer) getObject(bucket, name string) (mockObject, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	obj, ok := m.objects[objectKey(bucket, name)]
	return obj, ok
}

func (m *mockGCSServer) setFailHook(fn func(r *http.Request) (int, string)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.failHook = fn
}

func objectKey(bucket, name string) string {
	return bucket + "\x00" + name
}

func (m *mockGCSServer) objectJSON(obj mockObject) map[string]any {
	return map[string]any{
		"kind":           "storage#object",
		"id":             fmt.Sprintf("%s/%s/%d", obj.bucket, obj.name, obj.generation),
		"bucket":         obj.bucket,
		"name":           obj.name,
		"size":           strconv.Itoa(len(obj.data)),
		"contentType":    obj.contentType,
		"generation":     strconv.FormatInt(obj.generation, 10),
		"metageneration": "1",
		"timeCreated":    "2026-01-01T00:00:00Z",
		"updated":        "2026-01-01T00:00:00Z",
	}
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"code":    status,
			"message": msg,
		},
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (m *mockGCSServer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	m.mu.RLock()
	hook := m.failHook
	m.mu.RUnlock()
	if hook != nil {
		if status, msg := hook(r); status != 0 {
			writeJSONError(w, status, msg)
			return
		}
	}

	escPath := r.URL.EscapedPath()

	// Upload endpoints (JSON API)
	if strings.HasPrefix(escPath, "/upload/storage/v1/b/") && strings.HasSuffix(escPath, "/o") {
		bucketEnc := strings.TrimPrefix(escPath, "/upload/storage/v1/b/")
		bucketEnc = strings.TrimSuffix(bucketEnc, "/o")
		bucket, err := url.PathUnescape(bucketEnc)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		m.handleUpload(w, r, bucket)
		return
	}

	// Download endpoint (JSON API alt path)
	if strings.HasPrefix(escPath, "/download/storage/v1/b/") {
		rest := strings.TrimPrefix(escPath, "/download/storage/v1/b/")
		bucket, name, ok := splitBucketObject(rest)
		if !ok {
			writeJSONError(w, http.StatusNotFound, "invalid download path")
			return
		}
		m.handleDownload(w, bucket, name)
		return
	}

	// Standard JSON API endpoints
	if strings.HasPrefix(escPath, "/storage/v1/b/") {
		rest := strings.TrimPrefix(escPath, "/storage/v1/b/")

		// List objects: /storage/v1/b/{bucket}/o
		if strings.HasSuffix(rest, "/o") && r.Method == http.MethodGet {
			bucketEnc := strings.TrimSuffix(rest, "/o")
			bucket, err := url.PathUnescape(bucketEnc)
			if err != nil {
				writeJSONError(w, http.StatusBadRequest, err.Error())
				return
			}
			m.handleList(w, r, bucket)
			return
		}

		// Rewrite/copy: /storage/v1/b/{srcBucket}/o/{srcObject}/rewriteTo/b/{dstBucket}/o/{dstObject}
		if idx := strings.Index(rest, "/rewriteTo/b/"); idx != -1 && r.Method == http.MethodPost {
			srcPart := rest[:idx]
			dstPart := rest[idx+len("/rewriteTo/b/"):]
			srcBucket, srcObj, ok1 := splitBucketObject(srcPart)
			dstBucket, dstObj, ok2 := splitBucketObject(dstPart)
			if !ok1 || !ok2 {
				writeJSONError(w, http.StatusBadRequest, "invalid rewrite path")
				return
			}
			m.handleRewrite(w, srcBucket, srcObj, dstBucket, dstObj)
			return
		}

		// Single object operations: /storage/v1/b/{bucket}/o/{object}
		bucket, name, ok := splitBucketObject(rest)
		if !ok {
			writeJSONError(w, http.StatusNotFound, "not found")
			return
		}
		switch r.Method {
		case http.MethodGet:
			if r.URL.Query().Get("alt") == "media" {
				m.handleDownload(w, bucket, name)
				return
			}
			obj, exists := m.getObject(bucket, name)
			if !exists {
				writeJSONError(w, http.StatusNotFound, "object not found")
				return
			}
			writeJSON(w, http.StatusOK, m.objectJSON(obj))
			return
		case http.MethodDelete:
			m.handleDelete(w, bucket, name)
			return
		default:
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
	}

	// XML API download: GET /{bucket}/{object}
	if r.Method == http.MethodGet {
		trimmed := strings.TrimPrefix(escPath, "/")
		slash := strings.IndexByte(trimmed, '/')
		if slash > 0 && slash < len(trimmed)-1 {
			bucket, err1 := url.PathUnescape(trimmed[:slash])
			name, err2 := url.PathUnescape(trimmed[slash+1:])
			if err1 == nil && err2 == nil {
				m.handleDownload(w, bucket, name)
				return
			}
		}
	}

	writeJSONError(w, http.StatusNotFound, fmt.Sprintf("unhandled %s %s", r.Method, r.URL.RequestURI()))
}

func splitBucketObject(rest string) (bucket, object string, ok bool) {
	idx := strings.Index(rest, "/o/")
	if idx <= 0 {
		return "", "", false
	}
	b, err1 := url.PathUnescape(rest[:idx])
	o, err2 := url.PathUnescape(rest[idx+3:])
	if err1 != nil || err2 != nil || b == "" || o == "" {
		return "", "", false
	}
	return b, o, true
}

func (m *mockGCSServer) handleList(w http.ResponseWriter, r *http.Request, bucket string) {
	prefix := r.URL.Query().Get("prefix")
	m.mu.RLock()
	var keys []string
	for k, obj := range m.objects {
		if obj.bucket == bucket && strings.HasPrefix(obj.name, prefix) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	items := make([]map[string]any, 0, len(keys))
	for _, k := range keys {
		items = append(items, m.objectJSON(m.objects[k]))
	}
	m.mu.RUnlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"kind":  "storage#objects",
		"items": items,
	})
}

func (m *mockGCSServer) handleDownload(w http.ResponseWriter, bucket, name string) {
	obj, ok := m.getObject(bucket, name)
	if !ok {
		writeJSONError(w, http.StatusNotFound, "object not found")
		return
	}
	w.Header().Set("Content-Type", obj.contentType)
	w.Header().Set("X-Goog-Generation", strconv.FormatInt(obj.generation, 10))
	w.Header().Set("X-Goog-Metageneration", "1")
	if obj.chunked {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(obj.data)
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		return
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(obj.data)))
	w.Header().Set("X-Goog-Stored-Content-Length", strconv.Itoa(len(obj.data)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(obj.data)
}

func (m *mockGCSServer) handleDelete(w http.ResponseWriter, bucket, name string) {
	key := objectKey(bucket, name)
	m.mu.Lock()
	_, ok := m.objects[key]
	if ok {
		delete(m.objects, key)
	}
	m.mu.Unlock()
	if !ok {
		writeJSONError(w, http.StatusNotFound, "object not found")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (m *mockGCSServer) handleRewrite(w http.ResponseWriter, srcBucket, srcObj, dstBucket, dstObj string) {
	m.mu.Lock()
	src, ok := m.objects[objectKey(srcBucket, srcObj)]
	if !ok {
		m.mu.Unlock()
		writeJSONError(w, http.StatusNotFound, "source object not found")
		return
	}
	cp := make([]byte, len(src.data))
	copy(cp, src.data)
	dst := mockObject{
		bucket:      dstBucket,
		name:        dstObj,
		data:        cp,
		contentType: src.contentType,
		generation:  m.nextGen.Add(1),
	}
	m.objects[objectKey(dstBucket, dstObj)] = dst
	m.mu.Unlock()

	sizeStr := strconv.Itoa(len(dst.data))
	writeJSON(w, http.StatusOK, map[string]any{
		"kind":                "storage#rewriteResponse",
		"done":                true,
		"totalBytesRewritten": sizeStr,
		"objectSize":          sizeStr,
		"resource":            m.objectJSON(dst),
	})
}

func (m *mockGCSServer) handleUpload(w http.ResponseWriter, r *http.Request, bucket string) {
	uploadType := r.URL.Query().Get("uploadType")

	switch uploadType {
	case "multipart":
		mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || !strings.HasPrefix(mediaType, "multipart/") {
			writeJSONError(w, http.StatusBadRequest, "invalid multipart content-type")
			return
		}
		mr := multipart.NewReader(r.Body, params["boundary"])
		var meta struct {
			Name        string `json:"name"`
			ContentType string `json:"contentType"`
		}
		var data []byte
		partIdx := 0
		for {
			part, err := mr.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				writeJSONError(w, http.StatusBadRequest, err.Error())
				return
			}
			b, err := io.ReadAll(part)
			if err != nil {
				writeJSONError(w, http.StatusBadRequest, err.Error())
				return
			}
			if partIdx == 0 {
				if err := json.Unmarshal(b, &meta); err != nil {
					writeJSONError(w, http.StatusBadRequest, err.Error())
					return
				}
			} else if partIdx == 1 {
				data = b
			}
			partIdx++
		}
		if meta.Name == "" {
			writeJSONError(w, http.StatusBadRequest, "missing object name")
			return
		}
		if meta.ContentType == "" {
			meta.ContentType = "application/octet-stream"
		}
		obj := mockObject{
			bucket:      bucket,
			name:        meta.Name,
			data:        data,
			contentType: meta.ContentType,
			generation:  m.nextGen.Add(1),
		}
		m.mu.Lock()
		m.objects[objectKey(bucket, meta.Name)] = obj
		m.mu.Unlock()
		writeJSON(w, http.StatusOK, m.objectJSON(obj))

	case "media":
		name := r.URL.Query().Get("name")
		if name == "" {
			writeJSONError(w, http.StatusBadRequest, "missing object name")
			return
		}
		data, err := io.ReadAll(r.Body)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		ct := r.Header.Get("Content-Type")
		if ct == "" {
			ct = "application/octet-stream"
		}
		obj := mockObject{
			bucket:      bucket,
			name:        name,
			data:        data,
			contentType: ct,
			generation:  m.nextGen.Add(1),
		}
		m.mu.Lock()
		m.objects[objectKey(bucket, name)] = obj
		m.mu.Unlock()
		writeJSON(w, http.StatusOK, m.objectJSON(obj))

	case "resumable":
		if r.Method == http.MethodPost {
			var meta struct {
				Name string `json:"name"`
			}
			_ = json.NewDecoder(r.Body).Decode(&meta)
			if meta.Name == "" {
				meta.Name = r.URL.Query().Get("name")
			}
			if meta.Name == "" {
				writeJSONError(w, http.StatusBadRequest, "missing resumable object name")
				return
			}
			id := strconv.FormatInt(m.nextGen.Add(1), 10)
			m.mu.Lock()
			m.pending[id] = objectKey(bucket, meta.Name)
			m.mu.Unlock()
			w.Header().Set("Location", fmt.Sprintf("%s/upload/storage/v1/b/%s/o?uploadType=resumable&upload_id=%s", m.server.URL, url.PathEscape(bucket), id))
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.Method == http.MethodPut {
			id := r.URL.Query().Get("upload_id")
			m.mu.RLock()
			key, ok := m.pending[id]
			m.mu.RUnlock()
			if !ok {
				writeJSONError(w, http.StatusNotFound, "upload session not found")
				return
			}
			data, err := io.ReadAll(r.Body)
			if err != nil {
				writeJSONError(w, http.StatusBadRequest, err.Error())
				return
			}
			parts := strings.SplitN(key, "\x00", 2)
			obj := mockObject{
				bucket:      parts[0],
				name:        parts[1],
				data:        bytes.Clone(data),
				contentType: "application/octet-stream",
				generation:  m.nextGen.Add(1),
			}
			m.mu.Lock()
			delete(m.pending, id)
			m.objects[key] = obj
			m.mu.Unlock()
			writeJSON(w, http.StatusOK, m.objectJSON(obj))
			return
		}
		writeJSONError(w, http.StatusMethodNotAllowed, "unsupported resumable method")

	default:
		writeJSONError(w, http.StatusBadRequest, "unsupported uploadType: "+uploadType)
	}
}
