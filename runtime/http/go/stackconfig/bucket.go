package stackconfig

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode"
)

// The providers a bucket connection names in field_PROVIDER (#1088).
const (
	// BucketGCS is Google Cloud Storage, or an emulator of its API: the
	// provider of a connection that names none.
	BucketGCS = "gcs"
	// BucketS3 is Amazon S3, or a store that speaks its API, such as R2 or
	// MinIO.
	BucketS3 = "s3"
	// BucketAzure is Azure Blob Storage.
	BucketAzure = "azure"
	// BucketLocal is a directory on the host.
	BucketLocal = "local"
)

// Bucket is a bucket connection: how the server reaches a bucket an API it
// serves lists in its buckets (D54), on the provider it names (#1088). It
// holds no credential: on gcp the workload's own account reaches the
// bucket, on AWS and Azure the identity their default credential chains
// find, and an emulator checks none.
//
// A connection that names no provider is on GCS, as every connection the
// gcp and local targets derive is: field_NAME, and field_ENDPOINT when an
// emulator serves the bucket. The other members are read as the Rust and
// TypeScript runtimes read them:
//
//	field_PROVIDER    any               gcs (when unset), s3, azure or local
//	field_NAME        gcs, s3, azure (required); local
//	                                    the bucket's or the container's name
//	field_ENDPOINT    gcs, s3, azure    an http or https URL: an emulator, or
//	                                    an S3-compatible store such as R2
//	field_PREFIX      any               slash-separated segments every object
//	                                    name of the bucket begins with
//	field_REGION      s3                the bucket's region
//	field_PATH_STYLE  s3                true or false: whether the bucket is a
//	                                    path of the endpoint's URL
//	field_ACCOUNT     azure (required)  the storage account
//	field_ROOT        local (required)  the absolute path of the directory
//	field_URL         any               gs://<bucket>[/<prefix>],
//	                                    s3://<bucket>[/<prefix>],
//	                                    az://<container>[/<prefix>] or
//	                                    file:///<directory>, in place of
//	                                    PROVIDER, NAME, PREFIX and ROOT
type Bucket struct {
	// Name is the bucket's name with its provider: an Azure container's on
	// azure, and on local the directory's when field_NAME names none.
	Name string

	// Endpoint is the base URL of an emulator that serves the provider's
	// API in its place, such as the local target's fake-gcs-server, or of
	// an S3-compatible store, without a trailing slash; empty reaches the
	// provider itself.
	Endpoint string

	// Provider is where the bucket's objects are: BucketGCS, BucketS3,
	// BucketAzure or BucketLocal. Empty is BucketGCS.
	Provider string

	// Prefix is the segments every object name begins with, ending with a
	// slash, which the bucket adds to each name it is given and strips from
	// each name it answers; empty for the whole bucket.
	Prefix string

	// Region, on s3, is the bucket's region; empty takes the environment's
	// (AWS_REGION, AWS_DEFAULT_REGION), or us-east-1.
	Region string

	// PathStyle, on s3, is whether the bucket is a path of the endpoint's
	// URL (true) or its host (false); nil is a path.
	PathStyle *bool

	// Root, on local, is the absolute path of the directory that holds the
	// objects.
	Root string

	// Account, on azure, is the storage account.
	Account string
}

// LoadBucket reads the bucket field named field from the environment: the
// members Bucket lists, which field_PROVIDER picks, GCS's when it is
// unset, with field_ENDPOINT's trailing slashes dropped (D54, #1088). It
// refuses a required member that is not set, a member the provider does
// not read, an endpoint that is no http or https URL with a host, a prefix
// that is no slash-separated segments, a region, a path style, an account
// or a root that is no such thing, and a field_URL beside a member it
// stands in for. An R2 binding and its credential, which only a Worker
// reads, are refused.
func LoadBucket(field string) (Bucket, error) {
	return loadBucket(field, os.Getenv)
}

// bucketURLMembers are the members field_URL stands in for.
var bucketURLMembers = []string{"PROVIDER", "NAME", "PREFIX", "ROOT"}

// bucketMembers are the members a provider may read, in the order the
// checks name them.
var bucketMembers = []string{"NAME", "ENDPOINT", "REGION", "PATH_STYLE", "ACCOUNT", "ROOT"}

// bucketReads are the members a connection on each provider reads beside
// PROVIDER, PREFIX and URL, and whether each is required.
var bucketReads = map[string]map[string]bool{
	BucketGCS:   {"NAME": true, "ENDPOINT": false},
	BucketS3:    {"NAME": true, "ENDPOINT": false, "REGION": false, "PATH_STYLE": false},
	BucketAzure: {"NAME": true, "ACCOUNT": true, "ENDPOINT": false},
	BucketLocal: {"ROOT": true, "NAME": false},
}

func loadBucket(field string, getenv func(string) string) (Bucket, error) {
	if err := workerOnly(getenv, "an R2 binding", field+"_BINDING", field+"_R2_ACCOUNT", field+"_R2_ACCESS_KEY_ID", field+"_R2_TOKEN", field+"_R2_JURISDICTION"); err != nil {
		return Bucket{}, err
	}
	get := func(member string) string { return getenv(field + "_" + member) }
	values := map[string]string{}
	for _, member := range bucketMembers {
		values[member] = get(member)
	}
	provider := get("PROVIDER")
	prefix := get("PREFIX")
	var errs []error

	rawURL := get("URL")
	fromURL := rawURL != ""
	if fromURL {
		for _, member := range bucketURLMembers {
			if get(member) != "" {
				errs = append(errs, fmt.Errorf("environment variable %s_%s is set beside %s_URL, which stands in for it; set one or the other", field, member, field))
			}
		}
		parsed, ok := parseBucketURL(rawURL)
		if !ok {
			errs = append(errs, fmt.Errorf("environment variable %s_URL is %q; want gs://<bucket>[/<prefix>], s3://<bucket>[/<prefix>], az://<container>[/<prefix>] or file:///<directory>", field, rawURL))
			return Bucket{}, errors.Join(errs...)
		}
		provider, prefix = parsed.provider, parsed.prefix
		if parsed.provider == BucketLocal {
			values["ROOT"] = parsed.location
		} else {
			values["NAME"] = parsed.location
		}
	}

	if provider == "" {
		provider = BucketGCS
	}
	reads, known := bucketReads[provider]
	if !known {
		errs = append(errs, fmt.Errorf("environment variable %s_PROVIDER is %q; want gcs, s3, azure or local", field, provider))
		return Bucket{}, errors.Join(errs...)
	}
	for _, member := range bucketMembers {
		value := values[member]
		required, read := reads[member]
		switch {
		case read && required && value == "" && member == "NAME":
			// The message the readers gave before #1088.
			errs = append(errs, fmt.Errorf("required environment variable %s_NAME is not set", field))
		case read && required && value == "":
			errs = append(errs, fmt.Errorf("required environment variable %s_%s is not set: a bucket on %s reads it", field, member, provider))
		case !read && value != "":
			errs = append(errs, fmt.Errorf("environment variable %s_%s is set, which a bucket on %s does not read", field, member, provider))
		}
	}
	if endpoint := values["ENDPOINT"]; endpoint != "" && !endpointPattern.MatchString(endpoint) {
		errs = append(errs, fmt.Errorf("environment variable %s_ENDPOINT is %q; want an http or https URL", field, endpoint))
	}
	if region := values["REGION"]; region != "" && !isBucketRegion(region) {
		errs = append(errs, fmt.Errorf("environment variable %s_REGION is %q; want a region's name, such as us-east-1 or auto", field, region))
	}
	var pathStyle *bool
	switch style := values["PATH_STYLE"]; style {
	case "":
	case "true", "false":
		b := style == "true"
		pathStyle = &b
	default:
		errs = append(errs, fmt.Errorf("environment variable %s_PATH_STYLE is %q; want true or false", field, style))
	}
	if account := values["ACCOUNT"]; account != "" && !isStorageAccount(account) {
		errs = append(errs, fmt.Errorf("environment variable %s_ACCOUNT is %q; want a storage account's name: 3 to 24 lowercase letters and digits", field, account))
	}
	if root := values["ROOT"]; root != "" && !filepath.IsAbs(root) {
		errs = append(errs, fmt.Errorf("environment variable %s_ROOT is %q; want an absolute path", field, root))
	}
	normalized, ok := normalizeBucketPrefix(prefix)
	if !ok {
		source := "PREFIX"
		if fromURL {
			source = "URL's prefix"
		}
		errs = append(errs, fmt.Errorf("environment variable %s_%s is %q; want slash-separated segments, with no empty, . or .. segment, no leading slash, and no backslash or control character", field, source, prefix))
	}
	if len(errs) > 0 {
		return Bucket{}, errors.Join(errs...)
	}
	name := values["NAME"]
	if name == "" {
		name = values["ROOT"]
	}
	return Bucket{
		Name:      name,
		Endpoint:  strings.TrimRight(values["ENDPOINT"], "/"),
		Provider:  provider,
		Prefix:    normalized,
		Region:    values["REGION"],
		PathStyle: pathStyle,
		Root:      values["ROOT"],
		Account:   values["ACCOUNT"],
	}, nil
}

// parsedBucketURL is what a field_URL names.
type parsedBucketURL struct {
	provider string
	// location is the bucket's or the container's name, or on local the
	// directory.
	location string
	prefix   string
}

// parseBucketURL reads gs://<bucket>[/<prefix>], s3://<bucket>[/<prefix>],
// az://<container>[/<prefix>] and file:///<directory>.
func parseBucketURL(raw string) (parsedBucketURL, bool) {
	if path, ok := strings.CutPrefix(raw, "file://"); ok {
		// file:///<directory>: no host, and an absolute path.
		if !strings.HasPrefix(path, "/") || strings.IndexFunc(path, unicode.IsControl) >= 0 {
			return parsedBucketURL{}, false
		}
		return parsedBucketURL{provider: BucketLocal, location: path}, true
	}
	for _, scheme := range []struct{ prefix, provider string }{{"gs://", BucketGCS}, {"s3://", BucketS3}, {"az://", BucketAzure}} {
		rest, ok := strings.CutPrefix(raw, scheme.prefix)
		if !ok {
			continue
		}
		name, prefix, _ := strings.Cut(rest, "/")
		if name == "" || strings.ContainsAny(name, "?#@:") || strings.IndexFunc(name, unicode.IsControl) >= 0 {
			return parsedBucketURL{}, false
		}
		return parsedBucketURL{provider: scheme.provider, location: name, prefix: prefix}, true
	}
	return parsedBucketURL{}, false
}

// normalizeBucketPrefix is a prefix as a connection holds it: empty for
// none, and otherwise its segments with a slash after the last. It reports
// false for a prefix that is no slash-separated segments: one with a
// leading slash, an empty, . or .. segment, a backslash or a control
// character.
func normalizeBucketPrefix(prefix string) (string, bool) {
	if prefix == "" {
		return "", true
	}
	trimmed := strings.TrimSuffix(prefix, "/")
	if trimmed == "" || strings.Contains(prefix, `\`) || strings.IndexFunc(prefix, unicode.IsControl) >= 0 {
		return "", false
	}
	for _, segment := range strings.Split(trimmed, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return "", false
		}
	}
	return trimmed + "/", true
}

// isBucketRegion reports whether region is a region's name: letters,
// digits and hyphens, such as us-east-1, or R2's auto.
func isBucketRegion(region string) bool {
	if len(region) > 64 {
		return false
	}
	for i := 0; i < len(region); i++ {
		c := region[i]
		letter := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
		if !letter && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}

// isStorageAccount reports whether account is an Azure storage account's
// name: 3 to 24 lowercase letters and digits.
func isStorageAccount(account string) bool {
	if len(account) < 3 || len(account) > 24 {
		return false
	}
	for i := 0; i < len(account); i++ {
		c := account[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}
