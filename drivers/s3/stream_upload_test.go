package s3

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/pkg/http_range"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/credentials"
	"github.com/aws/aws-sdk-go/aws/session"
	awss3 "github.com/aws/aws-sdk-go/service/s3"
)

type streamTestObj struct{ name, path string }

func (o streamTestObj) GetSize() int64          { return -1 }
func (o streamTestObj) GetName() string         { return o.name }
func (o streamTestObj) ModTime() time.Time      { return time.Time{} }
func (o streamTestObj) CreateTime() time.Time   { return time.Time{} }
func (o streamTestObj) IsDir() bool             { return false }
func (o streamTestObj) GetHash() utils.HashInfo { return utils.HashInfo{} }
func (o streamTestObj) GetID() string           { return o.path }
func (o streamTestObj) GetPath() string         { return o.path }

type streamTestFile struct {
	*bytes.Reader
	model.Obj
	utils.Closers
}

func (f *streamTestFile) GetMimetype() string       { return "application/octet-stream" }
func (f *streamTestFile) NeedStore() bool           { return false }
func (f *streamTestFile) IsForceStreamUpload() bool { return true }
func (f *streamTestFile) GetExist() model.Obj       { return nil }
func (f *streamTestFile) SetExist(model.Obj)        {}
func (f *streamTestFile) RangeRead(http_range.Range) (io.Reader, error) {
	return nil, fmt.Errorf("not used")
}
func (f *streamTestFile) CacheFullAndWriter(*model.UpdateProgress, io.Writer) (model.File, error) {
	return nil, fmt.Errorf("not used")
}
func (f *streamTestFile) GetFile() model.File { return nil }

func TestPutStreamingMultipartIsBoundedAndCompletes(t *testing.T) {
	payload := bytes.Repeat([]byte("stream"), (80<<20)/6)
	payload = append(payload, bytes.Repeat([]byte("x"), (80<<20)-len(payload))...)
	var mu sync.Mutex
	var sizes []int
	var uploadIDs []string
	var active, maxActive atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Query().Has("uploads"):
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, `<InitiateMultipartUploadResult><UploadId>stream-test</UploadId></InitiateMultipartUploadResult>`)
		case r.Method == http.MethodPut && r.URL.Query().Get("uploadId") == "stream-test":
			current := active.Add(1)
			for {
				old := maxActive.Load()
				if current <= old || maxActive.CompareAndSwap(old, current) {
					break
				}
			}
			defer active.Add(-1)
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read part: %v", err)
			}
			time.Sleep(25 * time.Millisecond)
			mu.Lock()
			sizes = append(sizes, len(body))
			uploadIDs = append(uploadIDs, r.URL.Query().Get("uploadId"))
			partNo := len(sizes)
			mu.Unlock()
			w.Header().Set("ETag", strconv.Quote(fmt.Sprintf("part-%d", partNo)))
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && r.URL.Query().Get("uploadId") == "stream-test":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, `<CompleteMultipartUploadResult><ETag>"complete"</ETag></CompleteMultipartUploadResult>`)
		case r.Method == http.MethodDelete && r.URL.Query().Get("uploadId") == "stream-test":
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected S3 request: %s %s", r.Method, r.URL.String())
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	sess, err := session.NewSession(&aws.Config{
		Credentials: credentials.NewStaticCredentials("access", "secret", ""),
		Endpoint:    aws.String(server.URL), Region: aws.String("us-east-1"), S3ForcePathStyle: aws.Bool(true), MaxRetries: aws.Int(0),
	})
	if err != nil {
		t.Fatal(err)
	}
	d := &S3{Addition: Addition{Bucket: "bucket"}, client: awss3.New(sess)}
	fs := &streamTestFile{Reader: bytes.NewReader(payload), Obj: streamTestObj{name: "stream.bin", path: "/"}}
	if err := d.putStreamingMultipart(context.Background(), streamTestObj{name: "", path: "/"}, fs, func(float64) {}); err != nil {
		t.Fatalf("putStreamingMultipart: %v", err)
	}
	mu.Lock()
	got := append([]int(nil), sizes...)
	ids := append([]string(nil), uploadIDs...)
	mu.Unlock()
	sort.Ints(got)
	want := []int{16 << 20, 32 << 20, 32 << 20}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("part sizes=%v, want=%v", got, want)
	}
	if len(ids) != len(want) {
		t.Fatalf("upload IDs=%v, want %d parts", ids, len(want))
	}
	if got := maxActive.Load(); got > int32(streamMultipartWorkers) {
		t.Fatalf("max concurrent parts=%d, want <=%d", got, streamMultipartWorkers)
	}
}

func TestStreamMultipartSettingsBoundsOverrides(t *testing.T) {
	t.Setenv("OPENLIST_STREAM_MULTIPART_PART_MIB", "64")
	t.Setenv("OPENLIST_STREAM_MULTIPART_WORKERS", "8")
	partSize, workers := streamMultipartSettings()
	if partSize != 64<<20 || workers != 3 {
		t.Fatalf("override settings=(%d,%d), want (%d,3)", partSize, workers, 64<<20)
	}

	t.Setenv("OPENLIST_STREAM_MULTIPART_PART_MIB", "1")
	t.Setenv("OPENLIST_STREAM_MULTIPART_WORKERS", "99")
	partSize, workers = streamMultipartSettings()
	if partSize != 5<<20 || workers != 8 {
		t.Fatalf("lower/upper bounds=(%d,%d), want (%d,8)", partSize, workers, 5<<20)
	}

	t.Setenv("OPENLIST_STREAM_MULTIPART_PART_MIB", "64")
	t.Setenv("OPENLIST_STREAM_MULTIPART_WORKERS", "8")
	partSize, workers = streamMultipartSettings()
	if partSize != 64<<20 || workers != 3 {
		t.Fatalf("memory cap=(%d,%d), want (%d,3)", partSize, workers, 64<<20)
	}
}
