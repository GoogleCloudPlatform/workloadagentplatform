/*
Copyright 2024 Google LLC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    https://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package storage

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math/rand"
	"testing"
	"time"

	"cloud.google.com/go/storage"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/fsouza/fake-gcs-server/fakestorage"
)

func fakeServerParallel(bucketName string) *fakestorage.Server {
	return fakestorage.NewServer([]fakestorage.Object{
		{
			ObjectAttrs: fakestorage.ObjectAttrs{
				BucketName: bucketName,
				Name:       "object1.txt",
			},
			Content: testingContent1,
		},
		{
			ObjectAttrs: fakestorage.ObjectAttrs{
				BucketName: bucketName,
				Name:       "object2.txt",
			},
			Content: testingContent2,
		},
		{
			ObjectAttrs: fakestorage.ObjectAttrs{
				BucketName: bucketName,
				Name:       "object3.txt",
			},
			Content: testingContent3,
		},
		{
			ObjectAttrs: fakestorage.ObjectAttrs{
				BucketName: bucketName,
				Name:       "object4.txt",
			},
			Content: testingContent4,
		},
		{
			ObjectAttrs: fakestorage.ObjectAttrs{
				BucketName: bucketName,
				Name:       "emptyObject.txt",
			},
			Content: emptyContent,
		},
		{
			ObjectAttrs: fakestorage.ObjectAttrs{
				BucketName: bucketName,
				Name:       "largeObject.txt",
			},
			Content: testingLargeContent,
		},
		{
			ObjectAttrs: fakestorage.ObjectAttrs{
				BucketName: bucketName,
				Name:       "contentwEOL.txt",
			},
			Content: testingContentwEOL,
		},
	})
}

func bucketHandleParallel(bucketName string, server *fakestorage.Server) *storage.BucketHandle {
	return server.Client().Bucket(bucketName)
}

const (
	bucketNameParallel = "test-bucket"
)

var (
	defaultfakeServerParallel   = fakeServerParallel(bucketNameParallel)                              //	server for parallel tests
	defaultBucketHandleParallel = bucketHandleParallel(bucketNameParallel, defaultfakeServerParallel) //	bucket handle for parallel tests
	defaultPBufferSize          = 4
	deafultPartSize             = 10
	testingContent1             = []byte("test")                                         //	objSize = 4
	testingContent2             = []byte("test.")                                        //	objSize = 5
	testingContent3             = []byte("chunk-len")                                    //	objSize = 9
	testingContent4             = []byte("chunk-len.")                                   //	objSize = 10
	emptyContent                = []byte("")                                             //	objSize = 0
	testingLargeContent         = []byte("Testing when Read() is called multiple times") //	objSize = 44
	testingContentwEOL          = []byte("abc\n")                                        // content with explicit end of line, objSize = 4

	defaultParallelReader = func(objName string, content []byte, parallelworkers int) *ParallelReader {
		r := &ParallelReader{
			ctx:            context.Background(),
			objectSize:     int64(len(content)),
			partSizeBytes:  int64(deafultPartSize),
			workers:        make([]*downloadWorker, parallelworkers),
			idleWorkersIDs: make(chan int, parallelworkers),
		}
		for i := 0; i < len(r.workers); i++ {
			r.workers[i] = &downloadWorker{
				object: defaultBucketHandleParallel.Object(objName),
				buffer: make([]byte, r.partSizeBytes),
			}
		}
		return r
	}
)

func TestNewParallelReader(t *testing.T) {
	tests := []struct {
		name       string
		rw         ReadWriter
		decodedKey []byte
		wantErr    error
	}{
		{
			name: "NewParallelReaderSuccess",
			rw: ReadWriter{
				TotalBytes:              int64(len(testingContent1)),
				ChunkSizeMb:             DefaultChunkSizeMb,
				ParallelDownloadWorkers: 1,
				ParallelDownloadConnectParams: &ConnectParameters{
					StorageClient:    defaultStorageClient,
					BucketName:       bucketNameParallel,
					VerifyConnection: true,
				},
				ObjectName: "object1.txt",
			},
			wantErr: nil,
		},
		{
			name: "MultipleWorkersSuccess",
			rw: ReadWriter{
				TotalBytes:              int64(len(testingContent1)),
				ChunkSizeMb:             DefaultChunkSizeMb,
				ParallelDownloadWorkers: 16,
				ParallelDownloadConnectParams: &ConnectParameters{
					StorageClient:    defaultStorageClient,
					BucketName:       bucketNameParallel,
					VerifyConnection: true,
				},
				ObjectName: "object1.txt",
			},
			wantErr: nil,
		},
		{
			name: "MultipleWorkersEncryptionKeySuccess",
			rw: ReadWriter{
				TotalBytes:              int64(len(testingContent1)),
				ChunkSizeMb:             DefaultChunkSizeMb,
				ParallelDownloadWorkers: 16,
				ParallelDownloadConnectParams: &ConnectParameters{
					StorageClient:    defaultStorageClient,
					BucketName:       bucketNameParallel,
					VerifyConnection: true,
				},
				ObjectName: "object1.txt",
			},
			decodedKey: []byte("\ufffdL\ufffd\u001b\ufffd`\ufffd\ufffdl\u00151\ufffd4\u0006;\u0005\ufffd%]/\ufffd).\nk)\n\u001d*\ufffd\ufffd"),
			wantErr:    nil,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, gotErr := test.rw.NewParallelReader(context.Background(), test.decodedKey)
			if !cmp.Equal(gotErr, test.wantErr, cmpopts.EquateErrors()) {
				t.Errorf("NewParallelReader() = %v, want %v", gotErr, test.wantErr)
			}
		})
	}
}

func TestRead(t *testing.T) {
	tests := []struct {
		name       string
		r          *ParallelReader
		p          []byte
		wantBytes  int
		wantErr    error
		wantBuffer []byte
	}{
		{
			name:       "NilParallelReaderFailure",
			r:          nil,
			p:          make([]byte, defaultPBufferSize),
			wantBytes:  0,
			wantErr:    cmpopts.AnyError,
			wantBuffer: []byte(""),
		},
		{
			name:       "NoObjectFailure",
			r:          defaultParallelReader("", nil, 1),
			p:          make([]byte, defaultPBufferSize),
			wantBytes:  0,
			wantErr:    cmpopts.AnyError,
			wantBuffer: []byte(""),
		},
		{
			name:       "ReadSuccess",
			r:          defaultParallelReader("object1.txt", testingContent1, 1),
			p:          make([]byte, defaultPBufferSize),
			wantBytes:  (len(testingContent1)),
			wantErr:    nil,
			wantBuffer: testingContent1,
		},
		{
			name:       "ReadEmptySuccess",
			r:          defaultParallelReader("emptyObject.txt", emptyContent, 1),
			p:          make([]byte, defaultPBufferSize),
			wantBytes:  (len(emptyContent)),
			wantErr:    io.EOF,
			wantBuffer: emptyContent,
		},
		{
			name:       "ReadMoreThanPBufferSizeSuccess",
			r:          defaultParallelReader("object2.txt", testingContent2, 1),
			p:          make([]byte, defaultPBufferSize),
			wantBytes:  defaultPBufferSize,
			wantErr:    nil,
			wantBuffer: testingContent2[:defaultPBufferSize],
		},
		{
			name:       "ReadLargeContentSuccess",
			r:          defaultParallelReader("largeObject.txt", testingLargeContent, 1),
			p:          make([]byte, defaultPBufferSize),
			wantBytes:  defaultPBufferSize,
			wantErr:    nil,
			wantBuffer: testingLargeContent[:defaultPBufferSize],
		},
		{
			name:       "ReadLargeMutlipleWorkersSuccess",
			r:          defaultParallelReader("largeObject.txt", testingLargeContent, 4),
			p:          make([]byte, defaultPBufferSize),
			wantBytes:  defaultPBufferSize,
			wantErr:    nil,
			wantBuffer: testingLargeContent[:defaultPBufferSize],
		},
		{
			name:       "ReadContentwEOLSuccess",
			r:          defaultParallelReader("contentwEOL.txt", testingContentwEOL, 1),
			p:          make([]byte, defaultPBufferSize),
			wantBytes:  defaultPBufferSize,
			wantErr:    nil,
			wantBuffer: testingContentwEOL,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			gotBytes, gotErr := test.r.Read(test.p)
			gotBuffer := test.p[:gotBytes]

			if gotBytes != test.wantBytes {
				t.Errorf("Read() = %v, want %v", gotBytes, test.wantBytes)
			}
			if !bytes.Equal(gotBuffer, test.wantBuffer) {
				t.Errorf("Read() = %v, want %v", gotBuffer, test.wantBuffer)
			}
			if !cmp.Equal(gotErr, test.wantErr, cmpopts.EquateErrors()) {
				t.Errorf("Read() = %v, want %v", gotErr, test.wantErr)
			}
		})
	}
}

func TestReadContextCancel(t *testing.T) {
	// Call Read() with a cancelled context
	r := defaultParallelReader("largeObject.txt", testingLargeContent, 3)
	wantBytes := 0
	wantErr := cmpopts.AnyError

	r.objectOffset = 20
	r.idleWorkersIDs <- 0
	r.ctx, r.cancel = context.WithCancel(context.Background())
	r.cancel()

	gotBytes, gotErr := r.Read(make([]byte, defaultPBufferSize))
	if gotBytes != wantBytes {
		t.Errorf("Read() = %v, want %v", gotBytes, wantBytes)
	}
	if !cmp.Equal(gotErr, wantErr, cmpopts.EquateErrors()) {
		t.Errorf("Read() = %v, want %v", gotErr, wantErr)
	}
}

func TestReadMultiple(t *testing.T) {
	tests := []struct {
		name       string
		r          *ParallelReader
		p          []byte
		wantBytes  int
		wantErr    error
		wantBuffer []byte
	}{
		{
			name:       "ReadSuccess",
			r:          defaultParallelReader("object1.txt", testingContent1, 1),
			p:          make([]byte, defaultPBufferSize),
			wantBytes:  (len(testingContent1)),
			wantErr:    io.EOF,
			wantBuffer: testingContent1,
		},
		{
			name:       "ReadEmptySuccess",
			r:          defaultParallelReader("emptyObject.txt", emptyContent, 1),
			p:          make([]byte, defaultPBufferSize),
			wantBytes:  (len(emptyContent)),
			wantErr:    io.EOF,
			wantBuffer: emptyContent,
		},
		{
			name:       "ReadMoreThanPBufferSizeSuccess",
			r:          defaultParallelReader("object2.txt", testingContent2, 1),
			p:          make([]byte, defaultPBufferSize),
			wantBytes:  len(testingContent2),
			wantErr:    io.EOF,
			wantBuffer: testingContent2,
		},
		{
			name:       "ReadLessThanOneChunkSuccess",
			r:          defaultParallelReader("object3.txt", testingContent3, 1),
			p:          make([]byte, defaultPBufferSize),
			wantBytes:  len(testingContent3),
			wantErr:    io.EOF,
			wantBuffer: testingContent3,
		},
		{
			name:       "ReadOneChunkSuccess",
			r:          defaultParallelReader("object4.txt", testingContent4, 1),
			p:          make([]byte, defaultPBufferSize),
			wantBytes:  len(testingContent4),
			wantErr:    io.EOF,
			wantBuffer: testingContent4,
		},
		{
			name:       "ReadLargeContentSuccess",
			r:          defaultParallelReader("largeObject.txt", testingLargeContent, 1),
			p:          make([]byte, defaultPBufferSize),
			wantBytes:  len(testingLargeContent),
			wantErr:    io.EOF,
			wantBuffer: testingLargeContent,
		},
		{
			name:       "ReadLargeMultipleWorkersSuccess",
			r:          defaultParallelReader("largeObject.txt", testingLargeContent, 4),
			p:          make([]byte, defaultPBufferSize),
			wantBytes:  len(testingLargeContent),
			wantErr:    io.EOF,
			wantBuffer: testingLargeContent,
		},
		{
			name:       "ReadContentwEOLSuccess",
			r:          defaultParallelReader("contentwEOL.txt", testingContentwEOL, 1),
			p:          make([]byte, defaultPBufferSize),
			wantBytes:  defaultPBufferSize,
			wantErr:    io.EOF,
			wantBuffer: testingContentwEOL,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var gotBytes int
			var gotErr error
			var gotBuffer []byte
			for gotErr == nil {
				var currentBytes int
				currentBytes, gotErr = test.r.Read(test.p)
				gotBytes += currentBytes
				gotBuffer = append(gotBuffer, test.p[:currentBytes]...)
			}

			if gotBytes != test.wantBytes {
				t.Errorf("Read() = %v, want %v", gotBytes, test.wantBytes)
			}
			if !bytes.Equal(gotBuffer, test.wantBuffer) {
				t.Errorf("Read() = %v, want %v", gotBuffer, test.wantBuffer)
			}
			if !cmp.Equal(gotErr, test.wantErr, cmpopts.EquateErrors()) {
				t.Errorf("Read() = %v, want %v", gotErr, test.wantErr)
			}
		})
	}
}

func TestReadMultipleFaulty(t *testing.T) {
	// Create a parallel reader with one faulty worker
	r := defaultParallelReader("largeObject.txt", testingLargeContent, 5)
	p := make([]byte, defaultPBufferSize)
	wantErr := cmpopts.AnyError
	_, r.cancel = context.WithCancel(context.Background())
	r.workers[rand.Intn(4)] = nil
	var gotErr error
	for gotErr == nil {
		_, gotErr = r.Read(p)
	}

	// In case of context close, the bytesRead maybe not be 0
	if !cmp.Equal(gotErr, wantErr, cmpopts.EquateErrors()) {
		t.Errorf("Read() = %v, want %v", gotErr, wantErr)
	}
}

func TestFillWorkerBuffer(t *testing.T) {
	tests := []struct {
		name      string
		r         *ParallelReader
		worker    *downloadWorker
		startByte int64
		wantErr   error
	}{
		{
			name: "RangeReaderCreateFailure",
			r:    defaultParallelReader("object1.txt", testingContent1, 1),
			worker: &downloadWorker{
				object: defaultBucketHandleParallel.Object("object1.txt"),
				buffer: make([]byte, deafultPartSize),
			},
			startByte: 10, //	startByte is larger than the object size
			wantErr:   cmpopts.AnyError,
		},
		{
			name: "FillDataSuccess",
			r:    defaultParallelReader("object1.txt", testingContent1, 1),
			worker: &downloadWorker{
				object: defaultBucketHandleParallel.Object("object1.txt"),
				buffer: make([]byte, deafultPartSize),
			},
			wantErr: nil,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			gotErr := fillWorkerBuffer(test.r, test.worker, test.startByte)
			if !cmp.Equal(gotErr, test.wantErr, cmpopts.EquateErrors()) {
				t.Errorf("fillWorkerBuffer() = %v, want %v", gotErr, test.wantErr)
			}
		})
	}
}

func TestReaderClose(t *testing.T) {
	tests := []struct {
		name    string
		r       *ParallelReader
		p       []byte
		wantErr error
	}{
		{
			name:    "EmptyDataSuccess",
			r:       defaultParallelReader("emptyObject.txt", emptyContent, 1),
			p:       make([]byte, defaultPBufferSize),
			wantErr: nil,
		},
		{
			name:    "ReadAndCloseSuccess",
			r:       defaultParallelReader("object1.txt", testingContent1, 1),
			p:       make([]byte, defaultPBufferSize),
			wantErr: nil,
		},
		{
			name:    "ReadAndCloseLargeContentSuccess",
			r:       defaultParallelReader("largeObject.txt", testingLargeContent, 1),
			p:       make([]byte, defaultPBufferSize),
			wantErr: nil,
		},
		{
			name:    "ReadAndCloseLargeMultipleWorkersSuccess",
			r:       defaultParallelReader("largeObject.txt", testingLargeContent, 4),
			p:       make([]byte, defaultPBufferSize),
			wantErr: nil,
		},
		{
			name:    "ReadAndCloseContentwEOLSuccess",
			r:       defaultParallelReader("contentwEOL.txt", testingContentwEOL, 1),
			p:       make([]byte, defaultPBufferSize),
			wantErr: nil,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, test.r.cancel = context.WithTimeout(context.Background(), time.Millisecond*100)
			defer test.r.cancel()
			test.r.Read(test.p)
			gotErr := test.r.Close()
			if !cmp.Equal(gotErr, test.wantErr, cmpopts.EquateErrors()) {
				t.Errorf("Close() = %v, want %v", gotErr, test.wantErr)
			}
		})
	}
}

type scriptedRead struct {
	data []byte
	err  error
}

type scriptedReader struct {
	reads  []scriptedRead
	idx    int
	closed bool
}

func (s *scriptedReader) Read(p []byte) (int, error) {
	if s.idx >= len(s.reads) {
		return 0, io.EOF
	}
	cur := s.reads[s.idx]
	s.idx++
	n := copy(p, cur.data)
	return n, cur.err
}

func (s *scriptedReader) Close() error {
	s.closed = true
	return nil
}

func TestFillWorkerBuffer_EOFAndPartialReads(t *testing.T) {
	tests := []struct {
		name     string
		partSize int64
		reads    []scriptedRead
		wantData []byte
	}{
		{
			name:     "single_read_with_eof",
			partSize: 10,
			reads: []scriptedRead{
				{data: []byte("test"), err: io.EOF},
			},
			wantData: []byte("test"),
		},
		{
			name:     "multi_read_ending_with_eof",
			partSize: 10,
			reads: []scriptedRead{
				{data: []byte("chunk-"), err: nil},
				{data: []byte("len."), err: io.EOF},
			},
			wantData: []byte("chunk-len."),
		},
		{
			name:     "exact_buffer_fill_nil_err",
			partSize: 10,
			reads: []scriptedRead{
				{data: []byte("chunk-len."), err: nil},
			},
			wantData: []byte("chunk-len."),
		},
		{
			name:     "zero_byte_nil_err_then_eof",
			partSize: 10,
			reads: []scriptedRead{
				{data: nil, err: nil},
				{data: []byte("test"), err: io.EOF},
			},
			wantData: []byte("test"),
		},
		{
			name:     "empty_eof",
			partSize: 10,
			reads: []scriptedRead{
				{data: nil, err: io.EOF},
			},
			wantData: []byte{},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			reader := &scriptedReader{reads: tc.reads}
			r := &ParallelReader{
				ctx:           t.Context(),
				partSizeBytes: tc.partSize,
				newRangeReader: func(_ context.Context, _ *downloadWorker, _, _ int64) (io.Reader, error) {
					return reader, nil
				},
			}
			worker := &downloadWorker{
				buffer: make([]byte, tc.partSize),
			}

			if err := fillWorkerBuffer(r, worker, 0); err != nil {
				t.Fatalf("fillWorkerBuffer(%s) unexpected error: %v", tc.name, err)
			}
			wantLen := int64(len(tc.wantData))
			if worker.chunkSize != wantLen {
				t.Errorf("fillWorkerBuffer(%s) chunkSize = %d, want %d", tc.name, worker.chunkSize, wantLen)
			}
			if worker.BytesRemain != wantLen {
				t.Errorf("fillWorkerBuffer(%s) BytesRemain = %d, want %d", tc.name, worker.BytesRemain, wantLen)
			}
			if worker.bufferOffset != 0 {
				t.Errorf("fillWorkerBuffer(%s) bufferOffset = %d, want 0", tc.name, worker.bufferOffset)
			}
			gotData := worker.buffer[:worker.chunkSize]
			if diff := cmp.Diff(tc.wantData, gotData); diff != "" {
				t.Errorf("fillWorkerBuffer(%s) buffer mismatch (-want +got):\n%s", tc.name, diff)
			}
			if !reader.closed {
				t.Errorf("fillWorkerBuffer(%s) reader.closed = false, want true", tc.name)
			}
		})
	}
}

func TestFillWorkerBuffer_ReadError(t *testing.T) {
	readErr := errors.New("range read failed")
	tests := []struct {
		name  string
		reads []scriptedRead
	}{
		{
			name: "zero_bytes_with_error",
			reads: []scriptedRead{
				{data: nil, err: readErr},
			},
		},
		{
			name: "partial_bytes_with_error",
			reads: []scriptedRead{
				{data: []byte("abc"), err: readErr},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			reader := &scriptedReader{reads: tc.reads}
			r := &ParallelReader{
				ctx:           t.Context(),
				partSizeBytes: 10,
				newRangeReader: func(_ context.Context, _ *downloadWorker, _, _ int64) (io.Reader, error) {
					return reader, nil
				},
			}
			worker := &downloadWorker{
				buffer: make([]byte, 10),
			}

			err := fillWorkerBuffer(r, worker, 0)
			if !errors.Is(err, readErr) {
				t.Errorf("fillWorkerBuffer(%s) = %v, want wrapped %v", tc.name, err, readErr)
			}
			if !reader.closed {
				t.Errorf("fillWorkerBuffer(%s) reader.closed = false, want true", tc.name)
			}
		})
	}
}

func TestFillWorkerBuffer_CreateReaderError(t *testing.T) {
	createErr := errors.New("create range reader failed")
	r := &ParallelReader{
		ctx:           t.Context(),
		partSizeBytes: 10,
		newRangeReader: func(_ context.Context, _ *downloadWorker, _, _ int64) (io.Reader, error) {
			return nil, createErr
		},
	}
	worker := &downloadWorker{
		buffer: make([]byte, 10),
	}

	if err := fillWorkerBuffer(r, worker, 0); !errors.Is(err, createErr) {
		t.Errorf("fillWorkerBuffer() = %v, want wrapped %v", err, createErr)
	}
}

type zeroReader struct {
	closed bool
}

func (z *zeroReader) Read(_ []byte) (int, error) {
	return 0, nil
}

func (z *zeroReader) Close() error {
	z.closed = true
	return nil
}

func TestFillWorkerBuffer_ContextCanceledClosesReader(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	reader := &zeroReader{}
	r := &ParallelReader{
		ctx:           ctx,
		partSizeBytes: 10,
		newRangeReader: func(_ context.Context, _ *downloadWorker, _, _ int64) (io.Reader, error) {
			return reader, nil
		},
	}
	worker := &downloadWorker{
		buffer: make([]byte, 10),
	}

	if err := fillWorkerBuffer(r, worker, 0); err == nil {
		t.Errorf("fillWorkerBuffer(canceled) = nil, want non-nil error")
	}
	if !reader.closed {
		t.Errorf("fillWorkerBuffer(canceled) reader.closed = false, want true")
	}
}

func TestReadMultiple_EOFWithBytes(t *testing.T) {
	tests := []struct {
		name        string
		content     []byte
		partSize    int64
		numWorkers  int
		splitChunks bool
	}{
		{
			name:       "single_worker_single_read_eof",
			content:    testingContent1,
			partSize:   10,
			numWorkers: 1,
		},
		{
			name:       "multi_worker_single_read_eof",
			content:    testingLargeContent,
			partSize:   10,
			numWorkers: 4,
		},
		{
			name:        "multi_worker_split_read_ending_eof",
			content:     testingLargeContent,
			partSize:    10,
			numWorkers:  4,
			splitChunks: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			r := &ParallelReader{
				ctx:            ctx,
				cancel:         cancel,
				objectSize:     int64(len(tc.content)),
				partSizeBytes:  tc.partSize,
				workers:        make([]*downloadWorker, tc.numWorkers),
				idleWorkersIDs: make(chan int, tc.numWorkers),
				newRangeReader: func(_ context.Context, _ *downloadWorker, offset, length int64) (io.Reader, error) {
					end := offset + length
					if end > int64(len(tc.content)) {
						end = int64(len(tc.content))
					}
					chunk := tc.content[offset:end]
					if tc.splitChunks && len(chunk) > 1 {
						mid := len(chunk) / 2
						return &scriptedReader{
							reads: []scriptedRead{
								{data: chunk[:mid], err: nil},
								{data: chunk[mid:], err: io.EOF},
							},
						}, nil
					}
					return &scriptedReader{
						reads: []scriptedRead{
							{data: chunk, err: io.EOF},
						},
					}, nil
				},
			}
			for i := range r.workers {
				r.workers[i] = &downloadWorker{
					buffer: make([]byte, tc.partSize),
				}
			}

			type readResult struct {
				data []byte
				err  error
			}
			done := make(chan readResult, 1)
			go func() {
				var got []byte
				buf := make([]byte, defaultPBufferSize)
				for {
					n, err := r.Read(buf)
					got = append(got, buf[:n]...)
					if err != nil {
						done <- readResult{data: got, err: err}
						return
					}
				}
			}()

			select {
			case res := <-done:
				if !errors.Is(res.err, io.EOF) {
					t.Errorf("ParallelReader.Read(%s) final err = %v, want io.EOF", tc.name, res.err)
				}
				if diff := cmp.Diff(tc.content, res.data); diff != "" {
					t.Errorf("ParallelReader.Read(%s) data mismatch (-want +got):\n%s", tc.name, diff)
				}
			case <-time.After(3 * time.Second):
				cancel()
				t.Fatalf("ParallelReader.Read(%s) timed out waiting for completion", tc.name)
			}
		})
	}
}
