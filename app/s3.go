package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// stateBucketExists reports whether the account of cfg owns bucket name.
func stateBucketExists(ctx context.Context, cfg aws.Config, name string) (bool, error) {
	result, err := s3.NewFromConfig(cfg).ListBuckets(ctx, &s3.ListBucketsInput{})
	if err != nil {
		return false, fmt.Errorf("failed to list buckets: %w", err)
	}
	for _, b := range result.Buckets {
		if aws.ToString(b.Name) == name {
			return true, nil
		}
	}
	return false, nil
}

// createStateBucket creates bucket name in region.
func createStateBucket(ctx context.Context, cfg aws.Config, name, region string) error {
	in := &s3.CreateBucketInput{Bucket: aws.String(name)}
	// us-east-1 is the default and is refused as a LocationConstraint.
	if region != "us-east-1" {
		in.CreateBucketConfiguration = &s3types.CreateBucketConfiguration{
			LocationConstraint: s3types.BucketLocationConstraint(region),
		}
	}
	if _, err := s3.NewFromConfig(cfg).CreateBucket(ctx, in); err != nil {
		return fmt.Errorf("failed to create bucket %s in region %s: %w", name, region, err)
	}
	return nil
}

func checkBucketStateForEnv(env Env) error {
	return checkBucketStateForEnvWithRetry(env, false)
}

// checkBucketStateForEnvWithRetry creates env's state bucket when it does not
// exist, and offers a login when the session has expired.
func checkBucketStateForEnvWithRetry(env Env, isRetry bool) error {
	ctx := context.Background()
	cfg, err := terraformAWSIdentityFor(env).loadConfig(ctx)
	if err != nil {
		return err
	}
	exists, err := stateBucketExists(ctx, cfg, env.StateBucket)
	if err != nil {
		if !isRetry && strings.Contains(err.Error(), "unable to refresh SSO token") {
			fmt.Println("SSO token expired. Attempting to log in...")
			if _, err := runCommandWithOutput("aws", "sso", "login"); err != nil {
				return fmt.Errorf("failed to run 'aws sso login': %v", err)
			}
			return checkBucketStateForEnvWithRetry(env, true)
		}
		return err
	}
	if exists {
		fmt.Printf("✅ Bucket %s already exists\n", env.StateBucket)
		return nil
	}
	if err := createStateBucket(ctx, cfg, env.StateBucket, env.Region); err != nil {
		return err
	}
	fmt.Printf("✅ Bucket %s created successfully in region %s\n", env.StateBucket, env.Region)
	return nil
}
