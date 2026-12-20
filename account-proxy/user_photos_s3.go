package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"sync"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// User photo library objects live in their own private bucket (same
// Exoscale S3 account as everything else in account-proxy), same pattern
// as community_apps_s3.go. Keys: full/{pid}/{id}.jpg, thumb/{pid}/{id}.jpg.
const userPhotosBucket = "revivetendo-photos"

var (
	userPhotosS3Once   sync.Once
	userPhotosS3Client *minio.Client
)

func userPhotosS3() *minio.Client {
	userPhotosS3Once.Do(func() {
		if s3Endpoint == "" || s3AccessKey == "" {
			return
		}
		c, err := minio.New(s3Endpoint, &minio.Options{Creds: credentials.NewStaticV4(s3AccessKey, s3SecretKey, ""), Region: s3Region, Secure: true})
		if err != nil {
			log.Printf("user photos: S3 client: %v", err)
			return
		}
		userPhotosS3Client = c
		ctx := context.Background()
		exists, err := c.BucketExists(ctx, userPhotosBucket)
		if err == nil && !exists {
			if err := c.MakeBucket(ctx, userPhotosBucket, minio.MakeBucketOptions{Region: s3Region}); err != nil {
				log.Printf("user photos: create bucket: %v", err)
			}
		}
	})
	return userPhotosS3Client
}

func userPhotoFullKey(pid, id int64) string  { return fmt.Sprintf("full/%d/%d.jpg", pid, id) }
func userPhotoThumbKey(pid, id int64) string { return fmt.Sprintf("thumb/%d/%d.jpg", pid, id) }

func putUserPhotoObject(key string, data []byte) error {
	c := userPhotosS3()
	if c == nil {
		return fmt.Errorf("S3 not configured")
	}
	_, err := c.PutObject(context.Background(), userPhotosBucket, key, bytes.NewReader(data), int64(len(data)),
		minio.PutObjectOptions{ContentType: "image/jpeg"})
	return err
}

func getUserPhotoObject(key string) ([]byte, error) {
	c := userPhotosS3()
	if c == nil {
		return nil, fmt.Errorf("S3 not configured")
	}
	obj, err := c.GetObject(context.Background(), userPhotosBucket, key, minio.GetObjectOptions{})
	if err != nil {
		return nil, err
	}
	defer obj.Close()
	return io.ReadAll(obj)
}

func deleteUserPhotoObject(key string) {
	c := userPhotosS3()
	if c == nil {
		return
	}
	if err := c.RemoveObject(context.Background(), userPhotosBucket, key, minio.RemoveObjectOptions{}); err != nil {
		log.Printf("user photos: delete %s: %v", key, err)
	}
}
