package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// lockTableExists reports whether the DynamoDB table name exists.
func lockTableExists(ctx context.Context, cfg aws.Config, name string) (bool, error) {
	_, err := dynamodb.NewFromConfig(cfg).DescribeTable(ctx, &dynamodb.DescribeTableInput{
		TableName: aws.String(name),
	})
	var notFound *types.ResourceNotFoundException
	if errors.As(err, &notFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("failed to describe DynamoDB table %s: %w", name, err)
	}
	return true, nil
}

func checkDynamoDBTableForEnv(env Env) error {
	return checkDynamoDBTableForEnvWithRetry(env, false)
}

// checkDynamoDBTableForEnvWithRetry creates env's state lock table when it
// does not exist, and offers a login when the session has expired.
func checkDynamoDBTableForEnvWithRetry(env Env, isRetry bool) error {
	if env.StateLockTable == "" {
		return nil
	}
	ctx := context.Background()
	cfg, err := terraformAWSIdentityFor(env).loadConfig(ctx)
	if err != nil {
		return err
	}
	exists, err := lockTableExists(ctx, cfg, env.StateLockTable)
	if err != nil {
		if !isRetry && strings.Contains(err.Error(), "unable to refresh SSO token") {
			fmt.Println("SSO token expired. Attempting to log in...")
			if _, err := runCommandWithOutput("aws", "sso", "login"); err != nil {
				return fmt.Errorf("failed to run 'aws sso login': %v", err)
			}
			return checkDynamoDBTableForEnvWithRetry(env, true)
		}
		return err
	}
	if !exists {
		return createDynamoDBLockTable(ctx, cfg, env, os.Stdout)
	}
	fmt.Printf("✅ DynamoDB lock table %s already exists\n", env.StateLockTable)
	return nil
}

// createDynamoDBLockTable creates env's state lock table and waits until it
// can be used.
func createDynamoDBLockTable(ctx context.Context, cfg aws.Config, env Env, out io.Writer) error {
	if err := requestLockTable(ctx, cfg, env, out); err != nil {
		return err
	}
	return waitForLockTable(ctx, cfg, env, out)
}

// requestLockTable has AWS begin to create env's state lock table.
func requestLockTable(ctx context.Context, cfg aws.Config, env Env, out io.Writer) error {
	fmt.Fprintf(out, "📝 Creating DynamoDB lock table: %s\n", env.StateLockTable)

	_, err := dynamodb.NewFromConfig(cfg).CreateTable(ctx, &dynamodb.CreateTableInput{
		TableName:   aws.String(env.StateLockTable),
		BillingMode: types.BillingModePayPerRequest, // On-demand pricing
		KeySchema: []types.KeySchemaElement{
			{
				AttributeName: aws.String("LockID"),
				KeyType:       types.KeyTypeHash,
			},
		},
		AttributeDefinitions: []types.AttributeDefinition{
			{
				AttributeName: aws.String("LockID"),
				AttributeType: types.ScalarAttributeTypeS, // String type
			},
		},
		Tags: []types.Tag{
			{
				Key:   aws.String("Name"),
				Value: aws.String("Terraform State Locks"),
			},
			{
				Key:   aws.String("Project"),
				Value: aws.String(env.Project),
			},
			{
				Key:   aws.String("Environment"),
				Value: aws.String(env.Env),
			},
			{
				Key:   aws.String("ManagedBy"),
				Value: aws.String("meroku"),
			},
			{
				Key:   aws.String("Purpose"),
				Value: aws.String("Terraform state locking"),
			},
		},
	})

	if err != nil {
		return fmt.Errorf("failed to create DynamoDB table %s: %w", env.StateLockTable, err)
	}
	return nil
}

// waitForLockTable waits up to a minute until env's state lock table is active.
func waitForLockTable(ctx context.Context, cfg aws.Config, env Env, out io.Writer) error {
	fmt.Fprintf(out, "⏳ Waiting for table to become active...\n")
	waiter := dynamodb.NewTableExistsWaiter(dynamodb.NewFromConfig(cfg))
	err := waiter.Wait(ctx, &dynamodb.DescribeTableInput{
		TableName: aws.String(env.StateLockTable),
	}, 60*time.Second)

	if err != nil {
		return fmt.Errorf("timeout waiting for DynamoDB table %s to become active: %v", env.StateLockTable, err)
	}

	fmt.Fprintf(out, "✅ DynamoDB lock table %s created successfully in region %s\n", env.StateLockTable, env.Region)
	return nil
}

// GenerateStateLockTableName generates the default state lock table name based on project and env
func GenerateStateLockTableName(project, env string) string {
	return fmt.Sprintf("%s-terraform-locks-%s", project, env)
}
