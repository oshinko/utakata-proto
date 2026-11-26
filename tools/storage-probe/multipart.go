package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

const partSize = 8 << 20

// A section reader over this source lets the SDK retry without buffering a part.
type repeatedByte byte

func (value repeatedByte) ReadAt(p []byte, _ int64) (int, error) {
	for i := range p {
		p[i] = byte(value)
	}
	return len(p), nil
}

func checkMultipart(ctx context.Context, client *s3.Client, bucket, prefix string) (err error) {
	key := prefix + "stream.bin"
	defer cleanObjects(client, bucket, []string{key}, &err)
	return errors.Join(
		uploadMultipart(ctx, client, bucket, key, true),
		uploadMultipart(ctx, client, bucket, prefix+"aborted.bin", false),
	)
}

func uploadMultipart(ctx context.Context, client *s3.Client, bucket, key string, complete bool) (err error) {
	started, err := client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: &bucket, Key: &key})
	if err != nil {
		return fmt.Errorf("CreateMultipartUpload: %w", err)
	}
	id := started.UploadId
	if aws.ToString(id) == "" {
		return errors.New("CreateMultipartUpload returned an empty upload ID")
	}
	abort := func(ctx context.Context) error {
		_, err := client.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{
			Bucket: &bucket, Key: &key, UploadId: id,
		})
		return err
	}
	active := true
	defer func() {
		if active {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if abortErr := abort(ctx); abortErr != nil && !hasStatus(abortErr, 404) {
				err = errors.Join(err, fmt.Errorf("abort incomplete upload %q: %w", key, abortErr))
			}
		}
	}()

	want := sha256.New()
	var parts []types.CompletedPart
	for i := int32(1); i <= 2; i++ {
		body := io.NewSectionReader(repeatedByte(i), 0, partSize)
		part, err := client.UploadPart(ctx, &s3.UploadPartInput{
			Bucket: &bucket, Key: &key, UploadId: id, PartNumber: &i,
			Body: body, ContentLength: aws.Int64(partSize),
		})
		if err != nil {
			return fmt.Errorf("UploadPart %d: %w", i, err)
		}
		if !complete {
			pending, err := client.ListMultipartUploads(ctx, &s3.ListMultipartUploadsInput{Bucket: &bucket, Prefix: &key})
			if err != nil {
				return fmt.Errorf("ListMultipartUploads: %w", err)
			}
			if len(pending.Uploads) != 1 || aws.ToString(pending.Uploads[0].Key) != key ||
				aws.ToString(pending.Uploads[0].UploadId) != aws.ToString(id) {
				return fmt.Errorf("list multipart uploads did not return the active upload for %q", key)
			}
			if err := abort(ctx); err != nil {
				return fmt.Errorf("AbortMultipartUpload: %w", err)
			}
			active = false
			_, err = client.ListParts(ctx, &s3.ListPartsInput{Bucket: &bucket, Key: &key, UploadId: id})
			if !hasStatus(err, 404) {
				return fmt.Errorf("list parts after abort expected HTTP 404, got %v", err)
			}
			fmt.Println("PASS ListMultipartUploads, AbortMultipartUpload and immediate ListParts")
			return nil
		}
		parts = append(parts, types.CompletedPart{ETag: part.ETag, PartNumber: aws.Int32(i)})
		if _, err := io.Copy(want, io.NewSectionReader(repeatedByte(i), 0, partSize)); err != nil {
			return fmt.Errorf("hash generated part: %w", err)
		}
	}

	_, err = client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket: &bucket, Key: &key, UploadId: id,
		MultipartUpload: &types.CompletedMultipartUpload{Parts: parts},
	})
	if err != nil {
		return fmt.Errorf("CompleteMultipartUpload: %w", err)
	}
	active = false

	out, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: &bucket, Key: &key})
	if err != nil {
		return fmt.Errorf("get multipart object: %w", err)
	}
	defer out.Body.Close()
	got := sha256.New()
	size, err := io.Copy(got, io.LimitReader(out.Body, 2*partSize+1))
	if err != nil {
		return fmt.Errorf("stream multipart object: %w", err)
	}
	if size != 2*partSize || !bytes.Equal(got.Sum(nil), want.Sum(nil)) {
		return errors.New("multipart download size or SHA-256 mismatch")
	}
	fmt.Println("PASS multipart upload and streaming download (16 MiB, SHA-256 verified)")
	return nil
}
