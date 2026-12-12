/*
Copyright the Velero contributors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"context"
	"crypto/md5"
	"encoding/base64"
	"io"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/feature/s3/transfermanager"
	tmtypes "github.com/aws/aws-sdk-go-v2/feature/s3/transfermanager/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	smithy "github.com/aws/smithy-go"

	"github.com/pkg/errors"
	"github.com/sirupsen/logrus"

	veleroplugin "github.com/velero-io/velero/pkg/plugin/framework"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

const (
	s3URLKey                       = "s3Url"
	publicURLKey                   = "publicUrl"
	kmsKeyIDKey                    = "kmsKeyId"
	customerKeyEncryptionFileKey   = "customerKeyEncryptionFile"
	customerKeyEncryptionSecretKey = "customerKeyEncryptionSecret"
	s3ForcePathStyleKey            = "s3ForcePathStyle"
	bucketKey                      = "bucket"
	signatureVersionKey            = "signatureVersion"
	credentialsFileKey             = "credentialsFile"
	credentialProfileKey           = "profile"
	serverSideEncryptionKey        = "serverSideEncryption"
	insecureSkipTLSVerifyKey       = "insecureSkipTLSVerify"
	caCertKey                      = "caCert"
	enableSharedConfigKey          = "enableSharedConfig"
	taggingKey                     = "tagging"
	checksumAlgKey                 = "checksumAlgorithm"
	storageClassKey                = "storageClass"
)

type s3Interface interface {
	HeadObject(ctx context.Context, input *s3.HeadObjectInput, optFns ...func(*s3.Options)) (*s3.HeadObjectOutput, error)
	GetObject(ctx context.Context, input *s3.GetObjectInput, optFns ...func(*s3.Options)) (*s3.GetObjectOutput, error)
	ListObjectsV2(ctx context.Context, input *s3.ListObjectsV2Input, optFns ...func(*s3.Options)) (*s3.ListObjectsV2Output, error)
	DeleteObject(ctx context.Context, input *s3.DeleteObjectInput, optFns ...func(*s3.Options)) (*s3.DeleteObjectOutput, error)
}

type s3PresignInterface interface {
	PresignGetObject(ctx context.Context, input *s3.GetObjectInput, optFns ...func(options *s3.PresignOptions)) (*v4.PresignedHTTPRequest, error)
}

type ObjectStore struct {
	log                  logrus.FieldLogger
	s3                   s3Interface
	preSignS3            s3PresignInterface
	s3Uploader           *transfermanager.Client
	kmsKeyID             string
	sseCustomerKey       string
	sseCustomerKeyMd5    string
	signatureVersion     string
	serverSideEncryption string
	tagging              string
	checksumAlg          string
	storageClass         string
}

func newObjectStore(logger logrus.FieldLogger) *ObjectStore {
	return &ObjectStore{log: logger}
}

func (o *ObjectStore) Init(config map[string]string) error {
	if err := veleroplugin.ValidateObjectStoreConfigKeys(config,
		regionKey,
		s3URLKey,
		publicURLKey,
		kmsKeyIDKey,
		customerKeyEncryptionFileKey,
		customerKeyEncryptionSecretKey,
		s3ForcePathStyleKey,
		signatureVersionKey,
		credentialsFileKey,
		credentialProfileKey,
		serverSideEncryptionKey,
		insecureSkipTLSVerifyKey,
		enableSharedConfigKey,
		taggingKey,
		checksumAlgKey,
		storageClassKey,
	); err != nil {
		return err
	}

	var (
		region                      = config[regionKey]
		s3URL                       = config[s3URLKey]
		publicURL                   = config[publicURLKey]
		kmsKeyID                    = config[kmsKeyIDKey]
		customerKeyEncryptionFile   = config[customerKeyEncryptionFileKey]
		customerKeyEncryptionSecret = config[customerKeyEncryptionSecretKey]
		s3ForcePathStyleVal         = config[s3ForcePathStyleKey]
		credentialProfile           = config[credentialProfileKey]
		credentialsFile             = config[credentialsFileKey]
		serverSideEncryption        = config[serverSideEncryptionKey]
		insecureSkipTLSVerifyVal    = config[insecureSkipTLSVerifyKey]
		tagging                     = config[taggingKey]
		// note that bucket is automatically added to the config map
		// by the server from the ObjectStorageProviderConfig so
		// doesn't need to be explicitly set by the user within
		// config.
		bucket                = config[bucketKey]
		caCert                = config[caCertKey]
		s3ForcePathStyle      bool
		insecureSkipTLSVerify bool
		err                   error
	)

	if s3ForcePathStyleVal != "" {
		if s3ForcePathStyle, err = strconv.ParseBool(s3ForcePathStyleVal); err != nil {
			return errors.Wrapf(err, "could not parse %s (expected bool)", s3ForcePathStyleKey)
		}
	}

	if insecureSkipTLSVerifyVal != "" {
		if insecureSkipTLSVerify, err = strconv.ParseBool(insecureSkipTLSVerifyVal); err != nil {
			return errors.Wrapf(err, "could not parse %s (expected bool)", insecureSkipTLSVerifyKey)
		}
	}

	cfg, err := newConfigBuilder(o.log).WithRegion(region).
		WithProfile(credentialProfile).
		WithCredentialsFile(credentialsFile).
		WithTLSSettings(insecureSkipTLSVerify, caCert).Build()
	if err != nil {
		return errors.WithStack(err)
	}

	// AWS (not an alternate S3-compatible API) and region not
	// explicitly specified: determine the bucket's region.
	// getBucketRegion probes the bucket with a us-east-1 partition hint
	// and returns an error if the region cannot be determined.
	if s3URL == "" && region == "" {
		regionClient, err := newS3Client(cfg, s3URL, s3ForcePathStyle)
		if err != nil {
			return errors.WithStack(err)
		}
		region, err = getBucketRegion(context.Background(), regionClient, bucket, func(o *s3.Options) { o.Region = "us-east-1" })
		if err != nil {
			o.log.Errorf("Failed to determine bucket's region bucket: %s, error: %v", bucket, err)
			return err
		}
		cfg.Region = region
	}

	client, err := newS3Client(cfg, s3URL, s3ForcePathStyle)
	if err != nil {
		return errors.WithStack(err)
	}
	o.s3 = client
	o.s3Uploader = newS3Uploader(client)
	o.kmsKeyID = kmsKeyID
	o.serverSideEncryption = serverSideEncryption
	o.tagging = tagging

	// Validate that only one SSE method is used
	sseMethodsCount := 0
	if kmsKeyID != "" {
		sseMethodsCount++
	}
	if customerKeyEncryptionFile != "" {
		sseMethodsCount++
	}
	if customerKeyEncryptionSecret != "" {
		sseMethodsCount++
	}
	if sseMethodsCount > 1 {
		return errors.New("you can only use one of: kmsKeyId, customerKeyEncryptionFile, or customerKeyEncryptionSecret")
	}

	// Handle customer key from file
	if customerKeyEncryptionFile != "" {
		customerKey, err := readCustomerKey(customerKeyEncryptionFile)
		if err != nil {
			return err
		}
		o.sseCustomerKey = base64.StdEncoding.EncodeToString([]byte(customerKey))
		hash := md5.Sum([]byte(customerKey))
		o.sseCustomerKeyMd5 = base64.StdEncoding.EncodeToString(hash[:])
	}

	// Handle customer key from secret
	if customerKeyEncryptionSecret != "" {
		customerKey, err := readCustomerKeyFromSecret(customerKeyEncryptionSecret)
		if err != nil {
			return err
		}
		o.sseCustomerKey = base64.StdEncoding.EncodeToString([]byte(customerKey))
		hash := md5.Sum([]byte(customerKey))
		o.sseCustomerKeyMd5 = base64.StdEncoding.EncodeToString(hash[:])
	}

	if publicURL != "" {
		publicClient, err := newS3Client(cfg, publicURL, s3ForcePathStyle)
		if err != nil {
			return err
		}

		o.preSignS3 = s3.NewPresignClient(publicClient)
	} else {
		o.preSignS3 = s3.NewPresignClient(client)
	}
	if tagging != "" {
		err = CheckTags(tagging)
		if err != nil {
			return err
		}
	}
	if alg, ok := config[checksumAlgKey]; ok {
		if !validChecksumAlg(alg) {
			return errors.Errorf("invalid checksum algorithm: %s", alg)
		}
		o.checksumAlg = alg
	} else {
		o.checksumAlg = string(types.ChecksumAlgorithmCrc32)
	}
	if storageClass := config[storageClassKey]; storageClass != "" {
		if err := validateStorageClass(storageClass); err != nil {
			return err
		}
		o.storageClass = storageClass
	}
	return nil
}

// archiveStorageClasses keep objects in an archive tier that has to be
// restored before the objects can be read again. Velero reads backup metadata
// back from the bucket (backup sync, restores, downloads), so they can't be used.
var archiveStorageClasses = []types.StorageClass{
	types.StorageClassGlacier,
	types.StorageClassDeepArchive,
}

// validateStorageClass only rejects the archive classes. Other values are passed
// through as is, so S3-compatible backends can use their own storage classes.
// The match is exact, like S3's own: a lowercase "glacier" isn't a storage class.
func validateStorageClass(storageClass string) error {
	if slices.Contains(archiveStorageClasses, types.StorageClass(storageClass)) {
		return errors.Errorf("%s %s is not supported: objects in it can't be read without restoring them first", storageClassKey, storageClass)
	}
	return nil
}

// newS3UploaderOptions returns the transfer manager options for client. The
// transfer manager keeps its own RequestChecksumCalculation (default
// WhenSupported) and does not inherit the client's, so without this multipart
// UploadPart calls would still send trailing checksums that some S3-compatible
// backends reject. See https://github.com/velero-io/velero/issues/10543
//
// This is split out from newS3Uploader because transfermanager.Client stores
// its options unexported and exposes no accessor, so the options function is
// the only surface a test can assert against.
func newS3UploaderOptions(client *s3.Client) func(*transfermanager.Options) {
	return func(o *transfermanager.Options) {
		o.RequestChecksumCalculation = client.Options().RequestChecksumCalculation
	}
}

// newS3Uploader builds the multipart transfer manager for client.
func newS3Uploader(client *s3.Client) *transfermanager.Client {
	return transfermanager.New(client, newS3UploaderOptions(client))
}

func validChecksumAlg(alg string) bool {
	typedAlg := types.ChecksumAlgorithm(alg)
	return alg == "" || slices.Contains(typedAlg.Values(), typedAlg)
}

func readCustomerKey(customerKeyEncryptionFile string) (string, error) {
	if _, err := os.Stat(customerKeyEncryptionFile); err != nil {
		if os.IsNotExist(err) {
			return "", errors.Wrapf(err, "provided %s does not exist: %s", customerKeyEncryptionFileKey, customerKeyEncryptionFile)
		}
		return "", errors.Wrapf(err, "could not stat %s: %s", customerKeyEncryptionFileKey, customerKeyEncryptionFile)
	}

	fileHandle, err := os.Open(customerKeyEncryptionFile)
	if err != nil {
		return "", errors.Wrapf(err, "could not read %s: %s", customerKeyEncryptionFileKey, customerKeyEncryptionFile)
	}

	keyBytes := make([]byte, 32)
	nBytes, err := fileHandle.Read(keyBytes)
	if err != nil {
		return "", errors.Wrapf(err, "could not read %s: %s", customerKeyEncryptionFileKey, customerKeyEncryptionFile)
	}
	fileHandle.Close()

	if nBytes != 32 {
		return "", errors.Errorf("contents of %s (%s) are not exactly 32 bytes", customerKeyEncryptionFileKey, customerKeyEncryptionFile)
	}

	key := string(keyBytes)
	return key, nil
}

// readCustomerKeyFromSecret reads the SSE-C customer key from a Kubernetes secret
// The secretRef should be in the format "secretName/key"
// The namespace is determined from the VELERO_NAMESPACE environment variable
func readCustomerKeyFromSecret(secretRef string) (string, error) {
	parts := strings.Split(secretRef, "/")
	if len(parts) != 2 {
		return "", errors.Errorf("invalid secret reference format: %s, expected secretName/key", secretRef)
	}

	namespace := os.Getenv("VELERO_NAMESPACE")
	if namespace == "" {
		return "", errors.New("VELERO_NAMESPACE environment variable is not set")
	}

	secretName := parts[0]
	keyName := parts[1]

	// Create in-cluster config
	config, err := rest.InClusterConfig()
	if err != nil {
		return "", errors.Wrap(err, "failed to create in-cluster config")
	}

	// Create clientset
	clientset, err := kubernetes.NewForConfig(config)
	if err != nil {
		return "", errors.Wrap(err, "failed to create kubernetes client")
	}

	// Get the secret
	secret, err := clientset.CoreV1().Secrets(namespace).Get(context.TODO(), secretName, metav1.GetOptions{})
	if err != nil {
		return "", errors.Wrapf(err, "failed to get secret %s/%s", namespace, secretName)
	}

	// Get the key from the secret
	customerKeyData, exists := secret.Data[keyName]
	if !exists {
		return "", errors.Errorf("key %s not found in secret %s/%s", keyName, namespace, secretName)
	}

	// Validate the key length
	if len(customerKeyData) != 32 {
		return "", errors.Errorf("customer key from secret %s/%s/%s must be exactly 32 bytes, got %d bytes", namespace, secretName, keyName, len(customerKeyData))
	}

	return string(customerKeyData), nil
}

// wrapSSECError checks whether err is an AccessDenied response while SSE-C is
// configured, and if so, wraps it with guidance about the April 2026 S3 policy
// change that disables SSE-C by default on new buckets.
func (o *ObjectStore) wrapSSECError(err error, operation string) error {
	if err == nil || o.sseCustomerKey == "" {
		return err
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) && apiErr.ErrorCode() == "AccessDenied" {
		return errors.Wrapf(err,
			"%s failed: SSE-C encryption was denied by S3. "+
				"As of April 2026, new S3 buckets disable SSE-C by default. "+
				"Enable SSE-C on the bucket with the PutBucketEncryption API, or "+
				"switch to SSE-KMS (kmsKeyId) which does not require this step",
			operation,
		)
	}
	return err
}

func (o *ObjectStore) PutObject(bucket, key string, body io.Reader) error {
	input := o.buildUploadObjectInput(bucket, key, body)

	_, err := o.s3Uploader.UploadObject(context.Background(), input)
	if err != nil {
		return o.wrapSSECError(errors.Wrapf(err, "error putting object %s", key), "PutObject")
	}
	return nil
}

// buildUploadObjectInput constructs the UploadObjectInput for an upload, applying
// the ObjectStore's configured tagging, SSE, and checksum options. Each
// optional field is only set when the corresponding config is non-empty —
// some S3-compatible backends (notably Backblaze B2) reject requests that
// carry these headers with empty values, e.g. an empty `x-amz-tagging`
// header returns HTTP 400 "InvalidArgument: Unsupported header".
func (o *ObjectStore) buildUploadObjectInput(bucket, key string, body io.Reader) *transfermanager.UploadObjectInput {
	input := &transfermanager.UploadObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
		Body:   body,
	}

	if o.tagging != "" {
		input.Tagging = aws.String(o.tagging)
	}

	switch {
	// if kmsKeyID is not empty, assume a server-side encryption (SSE)
	// algorithm of "aws:kms"
	case o.kmsKeyID != "":
		input.ServerSideEncryption = "aws:kms"
		input.SSEKMSKeyID = &o.kmsKeyID
	// if sseCustomerKey is not empty, assume SSE-C encryption with AES256 algorithm
	case o.sseCustomerKey != "":
		input.SSECustomerAlgorithm = aws.String("AES256")
		input.SSECustomerKey = &o.sseCustomerKey
		input.SSECustomerKeyMD5 = &o.sseCustomerKeyMd5
	// otherwise, use the SSE algorithm specified, if any
	case o.serverSideEncryption != "":
		input.ServerSideEncryption = tmtypes.ServerSideEncryption(o.serverSideEncryption)
	}

	if o.checksumAlg != "" {
		input.ChecksumAlgorithm = tmtypes.ChecksumAlgorithm(o.checksumAlg)
	}

	if o.storageClass != "" {
		input.StorageClass = types.StorageClass(o.storageClass)
	}

	return input
}

// ObjectExists checks if there is an object with the given key in the object storage bucket.
func (o *ObjectStore) ObjectExists(bucket, key string) (bool, error) {
	log := o.log.WithFields(
		logrus.Fields{
			"bucket": bucket,
			"key":    key,
		},
	)

	input := &s3.HeadObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
	}

	if o.sseCustomerKey != "" {
		input.SSECustomerAlgorithm = aws.String("AES256")
		input.SSECustomerKey = &o.sseCustomerKey
		input.SSECustomerKeyMD5 = &o.sseCustomerKeyMd5
	}

	log.Debug("Checking if object exists")
	if _, err := o.s3.HeadObject(context.Background(), input); err != nil {
		log.Debug("Checking for AWS specific error information")
		var ne *types.NotFound
		if errors.As(err, &ne) {
			log.WithFields(
				logrus.Fields{
					"code":    ne.ErrorCode(),
					"message": ne.ErrorMessage(),
				},
			).Debug("Object doesn't exist - got not found")
			return false, nil
		}
		return false, o.wrapSSECError(errors.WithStack(err), "HeadObject")
	}

	log.Debug("Object exists")
	return true, nil
}

func (o *ObjectStore) GetObject(bucket, key string) (io.ReadCloser, error) {
	input := &s3.GetObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
	}

	if o.sseCustomerKey != "" {
		input.SSECustomerAlgorithm = aws.String("AES256")
		input.SSECustomerKey = &o.sseCustomerKey
		input.SSECustomerKeyMD5 = &o.sseCustomerKeyMd5
	}

	output, err := o.s3.GetObject(context.Background(), input)
	if err != nil {
		return nil, o.wrapSSECError(errors.Wrapf(err, "error getting object %s", key), "GetObject")
	}

	return output.Body, nil
}

func (o *ObjectStore) ListCommonPrefixes(bucket, prefix, delimiter string) ([]string, error) {
	input := &s3.ListObjectsV2Input{
		Bucket:    aws.String(bucket),
		Prefix:    aws.String(prefix),
		Delimiter: aws.String(delimiter),
	}
	var ret []string
	p := s3.NewListObjectsV2Paginator(o.s3, input)
	for p.HasMorePages() {
		page, err := p.NextPage(context.Background())
		if err != nil {
			return nil, errors.WithStack(err)
		}
		for _, prefix := range page.CommonPrefixes {
			ret = append(ret, *prefix.Prefix)
		}
	}
	return ret, nil
}

func (o *ObjectStore) ListObjects(bucket, prefix string) ([]string, error) {
	input := &s3.ListObjectsV2Input{
		Bucket: aws.String(bucket),
		Prefix: aws.String(prefix),
	}

	var ret []string
	p := s3.NewListObjectsV2Paginator(o.s3, input)
	for p.HasMorePages() {
		page, err := p.NextPage(context.Background())
		if err != nil {
			return nil, errors.WithStack(err)
		}
		for _, obj := range page.Contents {
			ret = append(ret, *obj.Key)
		}
	}
	// ensure that returned objects are in a consistent order so that the deletion logic deletes the objects before
	// the pseudo-folder prefix object for s3 providers (such as Quobyte) that return the pseudo-folder as an object.
	// See https://github.com/velero-io/velero/pull/999
	sort.Sort(sort.Reverse(sort.StringSlice(ret)))

	return ret, nil
}

func (o *ObjectStore) DeleteObject(bucket, key string) error {
	input := &s3.DeleteObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
	}

	_, err := o.s3.DeleteObject(context.Background(), input)

	return errors.Wrapf(err, "error deleting object %s", key)
}

func (o *ObjectStore) CreateSignedURL(bucket, key string, ttl time.Duration) (string, error) {
	input := &s3.GetObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
	}

	if o.sseCustomerKey != "" {
		input.SSECustomerAlgorithm = aws.String("AES256")
		input.SSECustomerKey = &o.sseCustomerKey
		input.SSECustomerKeyMD5 = &o.sseCustomerKeyMd5
	}

	req, err := o.preSignS3.PresignGetObject(context.Background(), input, func(opts *s3.PresignOptions) {
		opts.Expires = ttl
	})

	if err != nil {
		return "", o.wrapSSECError(errors.WithStack(err), "CreateSignedURL")
	}
	return req.URL, nil
}
