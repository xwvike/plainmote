// Package r2analytics reads bucket metrics using Cloudflare's GraphQL API.
package r2analytics

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"time"
)

type Client struct {
	account, bucket, token string
	http                   *http.Client
}

var r2Host = regexp.MustCompile(`^([0-9a-f]{32})(?:\.([a-z0-9-]+))?\.r2\.cloudflarestorage\.com$`)

func New(endpoint, bucket, token string) (*Client, error) {
	if token == "" {
		return nil, nil
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, errors.New("invalid R2 endpoint")
	}
	m := r2Host.FindStringSubmatch(u.Hostname())
	if u.Scheme != "https" || m == nil {
		return nil, errors.New("R2 analytics requires a Cloudflare R2 endpoint")
	}
	if m[2] != "" {
		bucket = m[2] + "_" + bucket
	}
	return &Client{
		account: m[1], bucket: bucket, token: token,
		http: &http.Client{Timeout: 12 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}, nil
}

type Storage struct {
	SampledAt     time.Time `json:"sampled_at"`
	Objects       int64     `json:"objects"`
	PayloadBytes  int64     `json:"payload_bytes"`
	MetadataBytes int64     `json:"metadata_bytes"`
}
type Usage struct {
	Bucket     string           `json:"bucket"`
	From       time.Time        `json:"from"`
	To         time.Time        `json:"to"`
	Storage    *Storage         `json:"storage"`
	Operations map[string]int64 `json:"operations"`
	Classes    map[string]int64 `json:"classes"`
}

// Unknown operations remain visible if Cloudflare extends the dataset.
func class(action string) string {
	switch action {
	case "ListBuckets", "PutBucket", "ListObjects", "ListObjectsV2", "PutObject", "CopyObject", "CompleteMultipartUpload", "CreateMultipartUpload", "LifecycleStorageTierTransition", "ListMultipartUploads", "UploadPart", "UploadPartCopy", "ListParts", "PutBucketEncryption", "PutBucketCors", "PutBucketLifecycleConfiguration":
		return "A"
	case "HeadBucket", "HeadObject", "GetObject", "UsageSummary", "GetBucketEncryption", "GetBucketLocation", "GetBucketCors", "GetBucketLifecycleConfiguration":
		return "B"
	case "DeleteObject", "DeleteObjects", "DeleteBucket", "AbortMultipartUpload":
		return "free"
	default:
		return "other"
	}
}

const query = `query Usage($account: string!, $bucket: string!, $from: Time!, $to: Time!) {
 viewer { accounts(filter:{accountTag:$account}) {
  storage:r2StorageAdaptiveGroups(limit:1,orderBy:[datetime_DESC],filter:{bucketName:$bucket,datetime_geq:$from,datetime_lt:$to}) {
    dimensions { datetime } max { objectCount payloadSize metadataSize }
  }
  operations:r2OperationsAdaptiveGroups(limit:1000,filter:{bucketName:$bucket,datetime_geq:$from,datetime_lt:$to}) {
    dimensions { actionType } sum { requests }
  }
 } }
}`

func (c *Client) Usage(ctx context.Context, from, to time.Time) (Usage, error) {
	out := Usage{Bucket: c.bucket, From: from, To: to, Operations: map[string]int64{}, Classes: map[string]int64{"A": 0, "B": 0, "free": 0, "other": 0}}
	body, err := json.Marshal(map[string]any{"query": query, "variables": map[string]any{"account": c.account, "bucket": c.bucket, "from": from, "to": to}})
	if err != nil {
		return out, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.cloudflare.com/client/v4/graphql", bytes.NewReader(body))
	if err != nil {
		return out, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := c.http.Do(req)
	if err != nil {
		return out, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return out, fmt.Errorf("Cloudflare returned HTTP %d", resp.StatusCode)
	}
	var reply struct {
		Errors []json.RawMessage
		Data   struct {
			Viewer struct {
				Accounts []struct {
					Storage []struct {
						Dimensions struct{ Datetime time.Time }
						Max        struct{ ObjectCount, PayloadSize, MetadataSize *int64 }
					}
					Operations []struct {
						Dimensions struct{ ActionType string }
						Sum        struct{ Requests *int64 }
					}
				}
			}
		}
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&reply); err != nil {
		return out, err
	}
	if len(reply.Errors) > 0 || len(reply.Data.Viewer.Accounts) != 1 {
		return out, errors.New("Cloudflare analytics query failed")
	}
	account := reply.Data.Viewer.Accounts[0]
	if account.Storage == nil || account.Operations == nil || len(account.Operations) >= 1000 {
		return out, errors.New("incomplete Cloudflare metrics")
	}
	if len(account.Storage) > 0 {
		s := account.Storage[0]
		if s.Dimensions.Datetime.IsZero() || s.Max.ObjectCount == nil || s.Max.MetadataSize == nil || s.Max.PayloadSize == nil {
			return out, errors.New("incomplete Cloudflare storage sample")
		}
		out.Storage = &Storage{s.Dimensions.Datetime, *s.Max.ObjectCount, *s.Max.PayloadSize, *s.Max.MetadataSize}
	}
	for _, entry := range account.Operations {
		action := entry.Dimensions.ActionType
		if action == "" || entry.Sum.Requests == nil {
			return out, errors.New("incomplete Cloudflare operation count")
		}
		out.Operations[action] += *entry.Sum.Requests
		out.Classes[class(action)] += *entry.Sum.Requests
	}
	return out, nil
}
