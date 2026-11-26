package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

func main() {
	endpoint := flag.String("endpoint", "", "S3 HTTPS endpoint")
	region := flag.String("region", "", "S3 signing region")
	bucket := flag.String("bucket", "", "existing test bucket")
	profile := flag.String("profile", "", "AWS shared configuration profile")
	prefix := flag.String("prefix", "", "parent key prefix for probe objects")
	pathStyle := flag.Bool("path-style", false, "use path-style addressing")
	flag.Parse()

	u, err := url.Parse(*endpoint)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" ||
		*region == "" || *bucket == "" {
		flag.Usage()
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(*region), config.WithSharedConfigProfile(*profile))
	if err == nil {
		_, err = cfg.Credentials.Retrieve(ctx)
	}
	if err == nil {
		client := s3.NewFromConfig(cfg, func(options *s3.Options) {
			options.BaseEndpoint = aws.String(*endpoint)
			options.UsePathStyle = *pathStyle
			options.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
			options.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
		})
		err = run(ctx, client, *bucket, *prefix)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, client *s3.Client, bucket, parentPrefix string) error {
	if parentPrefix != "" && !strings.HasSuffix(parentPrefix, "/") {
		parentPrefix += "/"
	}
	prefix := parentPrefix + "minimal-file-sharing-probe/" + rand.Text() + "/"
	fmt.Println("Probe prefix:", prefix)
	return errors.Join(
		checkObjects(ctx, client, bucket, prefix+"basic/"),
		checkConcurrentWrites(ctx, client, bucket, prefix+"conditional/"),
		checkUnicode(ctx, client, bucket, prefix+"unicode/"),
		checkMultipart(ctx, client, bucket, prefix+"multipart/"),
	)
}

func checkConcurrentWrites(ctx context.Context, client *s3.Client, bucket, prefix string) (err error) {
	key := prefix + "claim.txt"
	defer cleanObjects(client, bucket, []string{key}, &err)
	type writeResult struct {
		payload string
		err     error
	}
	results := make(chan writeResult, 2)
	start := make(chan struct{})
	for _, payload := range []string{"first writer", "second writer"} {
		go func() {
			<-start
			err := putConditional(ctx, client, bucket, key, payload)
			results <- writeResult{payload: payload, err: err}
		}()
	}
	close(start)
	winner, loser := <-results, <-results
	if winner.err != nil {
		winner, loser = loser, winner
	}
	if winner.err != nil || (!hasStatus(loser.err, 412) && !hasStatus(loser.err, 409)) {
		return fmt.Errorf("concurrent conditional put expected one success and one HTTP 412/409, got %v and %v", winner.err, loser.err)
	}
	if err := compare(ctx, client, bucket, key, []byte(winner.payload)); err != nil {
		return fmt.Errorf("concurrent conditional put did not preserve winner: %w", err)
	}
	fmt.Println("PASS competing PutObject If-None-Match requests")
	return nil
}

func checkObjects(ctx context.Context, client *s3.Client, bucket, prefix string) (err error) {
	first := prefix + "content/root.txt"
	second := prefix + "content/docs/nested.txt"
	third := prefix + "content/docs/sibling.txt"
	keys := []string{first, second, third}
	defer cleanObjects(client, bucket, keys, &err)

	body := []byte("storage probe\n")
	for _, key := range keys {
		if err := put(ctx, client, bucket, key, body); err != nil {
			return fmt.Errorf("put %q: %w", key, err)
		}
		if err := compare(ctx, client, bucket, key, body); err != nil {
			return fmt.Errorf("get immediately after put %q: %w", key, err)
		}
	}
	fmt.Println("PASS PutObject/GetObject, immediate read, hierarchical keys")

	if err := expectKeys(ctx, client, bucket, prefix, keys); err != nil {
		return fmt.Errorf("list immediately after put: %w", err)
	}
	fmt.Println("PASS ListObjectsV2 prefix, pagination, immediate listing")

	var conditionalErr error
	conflict := putConditional(ctx, client, bucket, first, "unexpected overwrite")
	if !hasStatus(conflict, 412) {
		conditionalErr = fmt.Errorf("conditional put expected HTTP 412, got %v", conflict)
	}
	if err := compare(ctx, client, bucket, first, body); err != nil {
		conditionalErr = errors.Join(conditionalErr, fmt.Errorf("conditional put changed or lost payload: %w", err))
	}
	if conditionalErr == nil {
		fmt.Println("PASS PutObject If-None-Match against an existing key")
	}

	_, err = client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &bucket, Key: &first})
	if err != nil {
		return errors.Join(conditionalErr, fmt.Errorf("DeleteObject: %w", err))
	}
	result, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: &bucket, Key: &first})
	if err == nil {
		result.Body.Close()
	}
	if !hasStatus(err, 404) {
		return errors.Join(conditionalErr, fmt.Errorf("get immediately after delete expected HTTP 404, got %v", err))
	}
	if err := expectKeys(ctx, client, bucket, prefix, keys[1:]); err != nil {
		return errors.Join(conditionalErr, fmt.Errorf("list immediately after delete: %w", err))
	}
	fmt.Println("PASS DeleteObject, immediate read and listing")

	if err := deleteBatch(ctx, client, bucket, second, third); err != nil {
		return errors.Join(conditionalErr, err)
	}
	if err := expectKeys(ctx, client, bucket, prefix, nil); err != nil {
		return errors.Join(conditionalErr, fmt.Errorf("list immediately after batch delete: %w", err))
	}
	fmt.Println("PASS DeleteObjects, immediate listing")
	if err := deleteBatch(ctx, client, bucket, second, third); err != nil {
		return errors.Join(conditionalErr, fmt.Errorf("repeat batch deletion for absent keys: %w", err))
	}
	fmt.Println("PASS repeated DeleteObjects for absent keys")
	return conditionalErr
}

func deleteBatch(ctx context.Context, client *s3.Client, bucket string, keys ...string) error {
	objects := make([]types.ObjectIdentifier, 0, len(keys))
	for _, key := range keys {
		objects = append(objects, types.ObjectIdentifier{Key: &key})
	}
	out, err := client.DeleteObjects(ctx, &s3.DeleteObjectsInput{
		Bucket: &bucket,
		Delete: &types.Delete{Objects: objects},
	})
	if err != nil {
		return fmt.Errorf("DeleteObjects: %w", err)
	}
	for _, failure := range out.Errors {
		err = errors.Join(err, fmt.Errorf("DeleteObjects %q: %s (%s)",
			aws.ToString(failure.Key), aws.ToString(failure.Code), aws.ToString(failure.Message)))
	}
	return err
}

func checkUnicode(ctx context.Context, client *s3.Client, bucket, prefix string) (err error) {
	key := prefix + "content/docs/日本語 +#%.txt"
	defer cleanObjects(client, bucket, []string{key}, &err)
	body := []byte("unicode key probe\n")
	if err := put(ctx, client, bucket, key, body); err != nil {
		return fmt.Errorf("put Unicode and special characters: %w", err)
	}
	if err := compare(ctx, client, bucket, key, body); err != nil {
		return fmt.Errorf("get Unicode and special characters: %w", err)
	}
	if err := expectKeys(ctx, client, bucket, prefix, []string{key}); err != nil {
		return fmt.Errorf("list Unicode and special characters: %w", err)
	}
	fmt.Println("PASS Unicode and special characters")
	return nil
}

func cleanObjects(client *s3.Client, bucket string, keys []string, probeErr *error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, key := range keys {
		_, err := client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &bucket, Key: &key})
		if err != nil {
			*probeErr = errors.Join(*probeErr, fmt.Errorf("cleanup %q: %w", key, err))
		}
	}
}

func put(ctx context.Context, client *s3.Client, bucket, key string, body []byte) error {
	_, err := client.PutObject(ctx, &s3.PutObjectInput{Bucket: &bucket, Key: &key, Body: bytes.NewReader(body)})
	return err
}

func putConditional(ctx context.Context, client *s3.Client, bucket, key, payload string) error {
	_, err := client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: &bucket, Key: &key, Body: strings.NewReader(payload), IfNoneMatch: aws.String("*"),
	})
	return err
}

func compare(ctx context.Context, client *s3.Client, bucket, key string, want []byte) error {
	result, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: &bucket, Key: &key})
	if err != nil {
		return err
	}
	defer result.Body.Close()
	actual, err := io.ReadAll(io.LimitReader(result.Body, int64(len(want))+1))
	if err != nil {
		return err
	}
	if !bytes.Equal(actual, want) {
		return fmt.Errorf("payload mismatch")
	}
	return nil
}

func expectKeys(ctx context.Context, client *s3.Client, bucket, prefix string, keys []string) error {
	want := make(map[string]bool, len(keys))
	for _, key := range keys {
		want[key] = true
	}
	pages := s3.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{
		Bucket: &bucket, Prefix: &prefix, MaxKeys: aws.Int32(1),
	}, func(options *s3.ListObjectsV2PaginatorOptions) {
		options.StopOnDuplicateToken = true
	})
	pageCount := 0
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return err
		}
		pageCount++
		for _, item := range page.Contents {
			key := aws.ToString(item.Key)
			if !want[key] {
				return fmt.Errorf("unexpected or duplicate key %q", key)
			}
			delete(want, key)
		}
	}
	if len(want) != 0 || pageCount < len(keys) {
		return fmt.Errorf("listing returned %d pages with %d expected keys missing", pageCount, len(want))
	}
	return nil
}

func hasStatus(err error, status int) bool {
	var responseErr *smithyhttp.ResponseError
	return errors.As(err, &responseErr) && responseErr.HTTPStatusCode() == status
}
