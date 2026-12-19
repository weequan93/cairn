// Create the bucket for a temporary, loopback-only native restore drill.
package main

import (
	"context"
	"log"
	"net"
	"os"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

func main() {
	address := os.Getenv("CAIRN_TEST_MINIO_ADDRESS")
	host, port, err := net.SplitHostPort(address)
	if err != nil || host != "127.0.0.1" || port == "" {
		log.Fatal("expected an ephemeral MinIO listener on loopback")
	}
	user, password := os.Getenv("MINIO_ROOT_USER"), os.Getenv("MINIO_ROOT_PASSWORD")
	if user != "cairn-lab" || password == "" {
		log.Fatal("missing temporary test credentials")
	}
	client, err := minio.New(address, &minio.Options{
		Creds:  credentials.NewStaticV4(user, password, ""),
		Region: "us-east-1", BucketLookup: minio.BucketLookupPath,
	})
	if err != nil {
		log.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	if err = client.MakeBucket(ctx, "incident-lab", minio.MakeBucketOptions{Region: "us-east-1"}); err != nil {
		log.Fatal(err)
	}
}
