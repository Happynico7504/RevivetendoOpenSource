package main

import (
	"context"
	"log"
	"sync"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// Community app sources, build output and the SDK zip live in their own
// bucket (private, like revivetendo-tv) on the same Exoscale S3 account
// used elsewhere in account-proxy (S3_ENDPOINT/S3_ACCESS_KEY/...).
// Keys: sources/{app_id}/{build_id}.zip, builds/{app_id}/{build_id}/{file},
// sdk/revivetendo-sdk.zip.
const communityAppsBucket = "revivetendo-apps"

var (
	communityAppsS3Once   sync.Once
	communityAppsS3Client *minio.Client
)

func communityAppsS3() *minio.Client {
	communityAppsS3Once.Do(func() {
		if s3Endpoint == "" || s3AccessKey == "" {
			return
		}
		c, err := minio.New(s3Endpoint, &minio.Options{Creds: credentials.NewStaticV4(s3AccessKey, s3SecretKey, ""), Region: s3Region, Secure: true})
		if err != nil {
			log.Printf("community apps: S3 client: %v", err)
			return
		}
		communityAppsS3Client = c
		ctx := context.Background()
		exists, err := c.BucketExists(ctx, communityAppsBucket)
		if err == nil && !exists {
			if err := c.MakeBucket(ctx, communityAppsBucket, minio.MakeBucketOptions{Region: s3Region}); err != nil {
				log.Printf("community apps: create bucket: %v", err)
			}
		}
	})
	return communityAppsS3Client
}
