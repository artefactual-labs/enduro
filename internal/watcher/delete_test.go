package watcher

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"gotest.tools/v3/assert"
)

type s3TestHTTPClient func(*http.Request) (*http.Response, error)

func (f s3TestHTTPClient) Do(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestDeleteS3Source(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		objectStatus int
		objectBody   string
		bucketStatus int
		deleteStatus int
		deleteBody   string
		wantError    string
	}{
		{name: "existing key", objectStatus: http.StatusOK, deleteStatus: http.StatusNoContent},
		{name: "missing key", objectStatus: http.StatusNotFound, bucketStatus: http.StatusOK},
		{name: "explicit missing key", objectStatus: http.StatusNotFound, objectBody: "<Error><Code>NoSuchKey</Code></Error>"},
		{name: "missing bucket", objectStatus: http.StatusNotFound, bucketStatus: http.StatusNotFound, wantError: "HeadBucket"},
		{name: "explicit missing bucket", objectStatus: http.StatusNotFound, objectBody: "<Error><Code>NoSuchBucket</Code></Error>", wantError: "NoSuchBucket"},
		{name: "object access denied", objectStatus: http.StatusForbidden, wantError: "HeadObject"},
		{name: "bucket access denied", objectStatus: http.StatusNotFound, bucketStatus: http.StatusForbidden, wantError: "HeadBucket"},
		{name: "delete access denied", objectStatus: http.StatusOK, deleteStatus: http.StatusForbidden, wantError: "DeleteObject"},
		{name: "key disappears before delete", objectStatus: http.StatusOK, deleteStatus: http.StatusNotFound, deleteBody: "<Error><Code>NoSuchKey</Code></Error>"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			const headObject = "HEAD /sources/bag.zip"
			const headBucket = "HEAD /sources"
			const deleteObject = "DELETE /sources/bag.zip"
			var requests []string
			client := s3.New(s3.Options{
				Region:       "us-east-1",
				BaseEndpoint: aws.String("https://s3.example.test"),
				Credentials:  aws.AnonymousCredentials{},
				UsePathStyle: true,
				HTTPClient: s3TestHTTPClient(func(req *http.Request) (*http.Response, error) {
					request := req.Method + " " + strings.TrimSuffix(req.URL.Path, "/")
					requests = append(requests, request)
					status, body := 0, ""
					switch request {
					case headObject:
						status, body = tt.objectStatus, tt.objectBody
					case headBucket:
						status = tt.bucketStatus
					case deleteObject:
						status, body = tt.deleteStatus, tt.deleteBody
					}
					if status == 0 {
						return nil, fmt.Errorf("unexpected request %s", request)
					}
					return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
				}),
			})
			svc := &serviceImpl{watchers: map[string]Watcher{
				"s3": &s3Watcher{s3Client: client, bucketName: "sources"},
			}}

			err := svc.Delete(t.Context(), "s3", "bag.zip")
			if tt.wantError == "" {
				assert.NilError(t, err)
			} else {
				assert.ErrorContains(t, err, tt.wantError)
			}
			wantRequests := []string{headObject}
			if tt.bucketStatus != 0 {
				wantRequests = append(wantRequests, headBucket)
			}
			if tt.deleteStatus != 0 {
				wantRequests = append(wantRequests, deleteObject)
			}
			assert.DeepEqual(t, requests, wantRequests)
		})
	}
}
