package main

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

type responseClient func(*http.Request) (*http.Response, error)

func (f responseClient) Do(request *http.Request) (*http.Response, error) {
	return f(request)
}

func TestDeleteBatchReportsErrorInSuccessfulResponse(t *testing.T) {
	client := s3.New(s3.Options{
		Region:       "jp-east-1",
		BaseEndpoint: aws.String("https://example.invalid"),
		Credentials:  aws.AnonymousCredentials{},
		HTTPClient: responseClient(func(request *http.Request) (*http.Response, error) {
			if request.Method != http.MethodPost || !request.URL.Query().Has("delete") {
				t.Fatalf("unexpected request: %s %s", request.Method, request.URL.Path)
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Body: io.NopCloser(strings.NewReader(`<DeleteResult>
<Deleted><Key>deleted.txt</Key></Deleted>
<Error><Key>denied.txt</Key><Code>AccessDenied</Code><Message>Access denied.</Message></Error>
</DeleteResult>`)),
			}, nil
		}),
	})
	err := deleteBatch(t.Context(), client, "test-bucket", "deleted.txt", "denied.txt")
	if err == nil || !strings.Contains(err.Error(), `"denied.txt": AccessDenied`) {
		t.Fatalf("want error naming the denied object, got %v", err)
	}
}

func TestConditionalPutSendsIfNoneMatch(t *testing.T) {
	client := s3.New(s3.Options{
		Region:       "jp-east-1",
		BaseEndpoint: aws.String("https://example.invalid"),
		Credentials:  aws.AnonymousCredentials{},
		HTTPClient: responseClient(func(request *http.Request) (*http.Response, error) {
			if request.Method != http.MethodPut || request.Header.Get("If-None-Match") != "*" {
				t.Fatalf("expected PUT with If-None-Match: *, got %s with %q",
					request.Method, request.Header.Get("If-None-Match"))
			}
			return &http.Response{
				StatusCode: http.StatusPreconditionFailed,
				Body:       io.NopCloser(strings.NewReader(`<Error><Code>PreconditionFailed</Code></Error>`)),
			}, nil
		}),
	})
	err := putConditional(t.Context(), client, "test-bucket", "object.txt", "payload")
	if !hasStatus(err, http.StatusPreconditionFailed) {
		t.Fatalf("expected HTTP 412, got %v", err)
	}
}
