package s3

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	stdpath "path"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/s3"
	log "github.com/sirupsen/logrus"
)

// The AWS SDK uploader cannot use its Concurrency setting when Body is only an
// io.Reader (which is the case for an OpenList WebDAV request): it must first
// serialize the entire stream. These bounds keep a streaming producer while
// allowing Telegram parts to overlap. Four 32 MiB buffers are independent of
// object size and stay below the service's 256 MiB request-memory budget.
const (
	// 32 MiB parts keep several Telegram uploads supplied without waiting for
	// a whole 64 MiB read from a WebDAV client. Four buffers remain below the
	// 256 MiB request-memory bound.
	streamMultipartPartSize = int64(32 << 20)
	streamMultipartWorkers  = 4
)

// streamMultipartSettings keeps the production defaults conservative while
// allowing isolated benchmarks to tune bounded buffers. S3 parts below 5 MiB
// are invalid. The buffer pool is capped at 192 MiB so the request retains
// headroom for the SDK, encryption frames, and HTTP bookkeeping while staying
// below the 256 MiB request-memory boundary.
func streamMultipartSettings() (int64, int) {
	partSize := streamMultipartPartSize
	if raw := strings.TrimSpace(os.Getenv("OPENLIST_STREAM_MULTIPART_PART_MIB")); raw != "" {
		if mib, err := strconv.ParseInt(raw, 10, 64); err == nil {
			if mib < 5 {
				mib = 5
			}
			if mib > 64 {
				mib = 64
			}
			partSize = mib << 20
		}
	}
	workers := streamMultipartWorkers
	if raw := strings.TrimSpace(os.Getenv("OPENLIST_STREAM_MULTIPART_WORKERS")); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil {
			if parsed < 1 {
				parsed = 1
			}
			if parsed > 8 {
				parsed = 8
			}
			workers = parsed
		}
	}
	// Keep the bounded input pool below the hard request-memory limit even
	// when both tuning knobs are supplied by an operator. The minimum worker
	// count remains one so a large part size still makes forward progress.
	const maxBufferedBytes = int64(192 << 20)
	maxWorkers := int(maxBufferedBytes / partSize)
	if maxWorkers < 1 {
		maxWorkers = 1
	}
	if workers > maxWorkers {
		workers = maxWorkers
	}
	return partSize, workers
}

type streamUploadWork struct {
	number int64
	data   []byte
	size   int
}

type streamUploadResult struct {
	part *s3.CompletedPart
	err  error
}

// putStreamingMultipart reads the incoming OpenList stream once, keeps a
// bounded pool of part buffers, and uploads parts concurrently. No complete
// object or full Telegram part is staged on disk.
func (d *S3) putStreamingMultipart(ctx context.Context, dstDir model.Obj, fs model.FileStreamer, up driver.UpdateProgress) error {
	partSize, workerCount := streamMultipartSettings()
	key := getKey(stdpath.Join(dstDir.GetPath(), fs.GetName()), false)
	contentType := fs.GetMimetype()
	created, err := d.client.CreateMultipartUploadWithContext(ctx, &s3.CreateMultipartUploadInput{
		Bucket:      &d.Bucket,
		Key:         &key,
		ContentType: &contentType,
	})
	if err != nil {
		return err
	}
	uploadID := aws.StringValue(created.UploadId)
	if uploadID == "" {
		return errors.New("create multipart upload returned an empty upload ID")
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	completed := false
	defer func() {
		if completed {
			return
		}
		abortCtx := context.WithoutCancel(ctx)
		if _, abortErr := d.client.AbortMultipartUploadWithContext(abortCtx, &s3.AbortMultipartUploadInput{
			Bucket:   &d.Bucket,
			Key:      &key,
			UploadId: &uploadID,
		}); abortErr != nil {
			log.Warnf("[s3] abort streaming multipart %s: %v", key, abortErr)
		}
	}()

	reader := driver.NewLimitedUploadStream(ctx, &driver.ReaderUpdatingProgress{
		Reader:         fs,
		UpdateProgress: up,
	})
	workCh := make(chan streamUploadWork)
	resultCh := make(chan streamUploadResult, workerCount)
	buffers := make(chan []byte, workerCount)
	for i := 0; i < workerCount; i++ {
		buffers <- make([]byte, partSize)
	}

	var firstErr error
	var errMu sync.Mutex
	var errOnce sync.Once
	setErr := func(e error) {
		if e == nil {
			return
		}
		errOnce.Do(func() {
			errMu.Lock()
			firstErr = e
			errMu.Unlock()
			cancel()
		})
	}

	var workers sync.WaitGroup
	for i := 0; i < workerCount; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for work := range workCh {
				if ctx.Err() != nil {
					buffers <- work.data
					continue
				}
				number := work.number
				out, uploadErr := d.client.UploadPartWithContext(ctx, &s3.UploadPartInput{
					Bucket:        &d.Bucket,
					Key:           &key,
					PartNumber:    &number,
					UploadId:      &uploadID,
					Body:          bytes.NewReader(work.data[:work.size]),
					ContentLength: aws.Int64(int64(work.size)),
				})
				if uploadErr != nil {
					buffers <- work.data
					setErr(uploadErr)
					continue
				}
				etag := aws.StringValue(out.ETag)
				buffers <- work.data
				if etag == "" {
					setErr(fmt.Errorf("streaming multipart part %d returned an empty ETag", number))
					continue
				}
				resultCh <- streamUploadResult{part: &s3.CompletedPart{ETag: aws.String(etag), PartNumber: aws.Int64(number)}}
			}
		}()
	}

	parts := make([]*s3.CompletedPart, 0)
	var partsMu sync.Mutex
	var collector sync.WaitGroup
	collector.Add(1)
	go func() {
		defer collector.Done()
		for result := range resultCh {
			if result.err != nil {
				setErr(result.err)
				continue
			}
			if result.part != nil {
				partsMu.Lock()
				parts = append(parts, result.part)
				partsMu.Unlock()
			}
		}
	}()

	var producer sync.WaitGroup
	producer.Add(1)
	go func() {
		defer producer.Done()
		defer close(workCh)
		var number int64 = 1
		for {
			select {
			case <-ctx.Done():
				return
			case data := <-buffers:
				n, readErr := io.ReadFull(reader, data)
				if n == 0 && readErr == io.EOF {
					buffers <- data
					return
				}
				if readErr != nil && readErr != io.ErrUnexpectedEOF && readErr != io.EOF {
					buffers <- data
					setErr(readErr)
					return
				}
				work := streamUploadWork{number: number, data: data, size: n}
				select {
				case workCh <- work:
					number++
				case <-ctx.Done():
					buffers <- data
					return
				}
				if readErr == io.ErrUnexpectedEOF || readErr == io.EOF {
					return
				}
			}
		}
	}()
	producer.Wait()
	workers.Wait()
	close(resultCh)
	collector.Wait()
	errMu.Lock()
	err = firstErr
	errMu.Unlock()
	if err != nil {
		return err
	}

	// Results are emitted in completion order; S3 requires ascending part
	// numbers in CompleteMultipartUpload.
	partsMu.Lock()
	sort.Slice(parts, func(i, j int) bool {
		return aws.Int64Value(parts[i].PartNumber) < aws.Int64Value(parts[j].PartNumber)
	})
	partCount := len(parts)
	partsMu.Unlock()
	if partCount == 0 {
		return errors.New("streaming multipart upload produced no parts")
	}
	partsMu.Lock()
	_, err = d.client.CompleteMultipartUploadWithContext(ctx, &s3.CompleteMultipartUploadInput{
		Bucket:   &d.Bucket,
		Key:      &key,
		UploadId: &uploadID,
		MultipartUpload: &s3.CompletedMultipartUpload{
			Parts: parts,
		},
	})
	partsMu.Unlock()
	if err != nil {
		return err
	}
	completed = true
	return nil
}
