// SPDX-License-Identifier: MIT

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"

	"github.com/JayJamieson/ajar/source"
	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// s3Config is ajar.json's "source": { "s3": { ... } }. Bundle the code in
// the bucket to one file: a module the entry imports is fetched on the
// sandbox's owner goroutine, and timers wait for the round trip (see
// source.Source).
type s3Config struct {
	Bucket string `json:"bucket"`
	Prefix string `json:"prefix"`
	// Region overrides the region from the AWS environment and config files.
	Region string `json:"region"`
	// Endpoint is the base URL of an S3-compatible store, such as MinIO.
	Endpoint string `json:"endpoint"`
	// PathStyle puts the bucket in the path rather than the host name, as
	// most S3-compatible stores need.
	PathStyle bool `json:"pathStyle"`
}

// newS3Source builds a source over the AWS SDK, with credentials from the
// standard AWS chain: environment, shared config and credentials files, SSO,
// and the instance or container role.
func newS3Source(ctx context.Context, raw json.RawMessage) (source.Source, error) {
	var c s3Config
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("%s: source.s3: %w", ConfigFile, err)
	}
	if c.Bucket == "" {
		return nil, fmt.Errorf("%s: source.s3 needs a bucket", ConfigFile)
	}
	var opts []func(*awsconfig.LoadOptions) error
	if c.Region != "" {
		opts = append(opts, awsconfig.WithRegion(c.Region))
	}
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("loading AWS config: %w", err)
	}
	client := s3.NewFromConfig(awsCfg, func(o *s3.Options) {
		if c.Endpoint != "" {
			o.BaseEndpoint = aws.String(c.Endpoint)
		}
		o.UsePathStyle = c.PathStyle
		// S3-compatible stores often send no checksum; the SDK would log a
		// debug line to stderr for every module fetched.
		o.DisableLogOutputChecksumValidationSkipped = true
	})
	return source.S3(s3Getter{client}, c.Bucket, c.Prefix), nil
}

// s3Getter adapts the SDK's client to source.S3Getter.
type s3Getter struct{ client *s3.Client }

func (g s3Getter) GetObject(ctx context.Context, bucket, key string) (io.ReadCloser, string, error) {
	out, err := g.client.GetObject(ctx, &s3.GetObjectInput{Bucket: &bucket, Key: &key})
	if err != nil {
		var noKey *types.NoSuchKey
		var resp *awshttp.ResponseError
		if errors.As(err, &noKey) || (errors.As(err, &resp) && resp.HTTPStatusCode() == http.StatusNotFound) {
			return nil, "", fmt.Errorf("%w: %v", fs.ErrNotExist, err)
		}
		return nil, "", err
	}
	return out.Body, aws.ToString(out.ETag), nil
}
