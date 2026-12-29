package main

// state_lock_preflight.go clears a state lock whose run is gone before a
// deploy starts, so no step of the deploy fails on it.
//
// Terraform releases its lock when it exits normally or is interrupted. A run
// killed outright (a closed terminal, a crash, kill -9) leaves the lock in the
// state bucket, and every later plan, import or apply fails on it. When the
// lock was taken on this machine and the process lookup confirms that its
// holder is gone, nothing can still be writing the state, and the lock is
// released by a delete conditional on the object that was inspected. A lock
// held by a live run, taken on another machine, or whose holder cannot be
// checked stops the deploy with the reason instead.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
)

// stateLockKey is the object terraform's native S3 locking writes for the
// workspace in TF_WORKSPACE: the state object's key plus ".tflock", the same
// string as terraformBackend.LockKey().
func stateLockKey(e Env) string {
	return eventsStateObjectKey(e.StateFile, os.Getenv("TF_WORKSPACE")) + ".tflock"
}

// errStateLockChanged is a conditional delete that found another object at
// the lock key than the one that was inspected: nothing was deleted.
var errStateLockChanged = errors.New("the state lock is no longer the object that was inspected; nothing was deleted")

func stateBucketClient(ctx context.Context, e Env) (*s3.Client, error) {
	cfg, err := terraformAWSIdentityFor(e).loadConfig(ctx)
	if err != nil {
		return nil, err
	}
	return s3.NewFromConfig(cfg), nil
}

// stateLockReader returns the lock on the environment's state, if any.
var stateLockReader = func(ctx context.Context, e Env) (stateLock, bool, error) {
	client, err := stateBucketClient(ctx, e)
	if err != nil {
		return stateLock{}, false, err
	}
	obj, err := client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(e.StateBucket),
		Key:    aws.String(stateLockKey(e)),
	})
	if err != nil {
		var noKey *types.NoSuchKey
		if errors.As(err, &noKey) {
			return stateLock{}, false, nil
		}
		return stateLock{}, false, fmt.Errorf("reading the state lock: %w", err)
	}
	defer obj.Body.Close()
	body, err := io.ReadAll(obj.Body)
	if err != nil {
		return stateLock{}, false, fmt.Errorf("reading the state lock: %w", err)
	}
	var l stateLock
	if err := json.Unmarshal(body, &l); err != nil || l.ID == "" {
		return stateLock{}, false, fmt.Errorf("the state lock is not terraform's lock format: %s", body)
	}
	l.ETag = aws.ToString(obj.ETag)
	return l, true, nil
}

// stateLockRemover deletes the lock object only while it is still the object
// with etag (DeleteObject with If-Match), so a lock taken by someone else
// after the read is never removed. A lock already gone is success; another
// object at the key is errStateLockChanged.
var stateLockRemover = func(ctx context.Context, e Env, etag string) error {
	if etag == "" {
		return fmt.Errorf("refusing to delete the state lock %s without the ETag of the read", stateLockKey(e))
	}
	client, err := stateBucketClient(ctx, e)
	if err != nil {
		return err
	}
	_, err = client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket:  aws.String(e.StateBucket),
		Key:     aws.String(stateLockKey(e)),
		IfMatch: aws.String(etag),
	})
	return classifyLockDeleteError(err)
}

// classifyLockDeleteError maps a conditional delete's answer: success and
// 404 NoSuchKey are nil, 412 PreconditionFailed is errStateLockChanged.
func classifyLockDeleteError(err error) error {
	if err == nil {
		return nil
	}
	var noKey *types.NoSuchKey
	if errors.As(err, &noKey) {
		return nil
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "NoSuchKey":
			return nil
		case "PreconditionFailed":
			return errStateLockChanged
		}
	}
	var respErr *awshttp.ResponseError
	if errors.As(err, &respErr) {
		switch respErr.HTTPStatusCode() {
		case http.StatusNotFound:
			return nil
		case http.StatusPreconditionFailed:
			return errStateLockChanged
		}
	}
	return err
}

// stateLockReport is the lock on an environment's state and what meroku found
// about the run that took it.
type stateLockReport struct {
	Lock   stateLock
	Holder lockHolder
	// UnlockCommand releases the lock. It is safe only when that run has ended.
	UnlockCommand string
}

// inspectStateLock reads the lock on e's state and looks for its holder. It
// deletes nothing. The report is nil when the state is not locked.
func inspectStateLock(ctx context.Context, e Env) (*stateLockReport, error) {
	if e.StateBucket == "" || e.StateFile == "" {
		return nil, nil
	}
	lock, held, err := stateLockReader(ctx, e)
	if err != nil || !held {
		return nil, err
	}
	envDir, _ := filepath.Abs(envTerraformDir(e.Env))
	return &stateLockReport{
		Lock:          lock,
		Holder:        findLockHolder(lock, envDir),
		UnlockCommand: terraformForceUnlockHint(e.Env, lock.ID),
	}, nil
}

// clearStaleStateLock releases a lock left by a run that is gone, and stops
// the deploy on a lock that something may still be using.
func clearStaleStateLock(ctx context.Context, e Env) error {
	report, err := inspectStateLock(ctx, e)
	if err != nil {
		// Unreadable is not proof of a lock. Terraform reports a real one.
		fmt.Printf("⚠️  Could not check the state lock: %v\n", err)
		return nil
	}
	if report == nil {
		return nil
	}

	lock, h := report.Lock, report.Holder
	switch {
	case h.Meroku && h.Liveness == lockAlive:
		return fmt.Errorf("%s's state is locked by a meroku terraform upgrade still running on this machine (meroku PID %d, started %s); let it finish, then deploy again",
			e.Env, h.PID, lock.Created)
	case h.Meroku && h.Liveness != lockDead:
		return errors.New(merokuLockUnknownText(e.Env, lock))
	case h.Liveness == lockAlive && h.PID != 0:
		return fmt.Errorf("%s's state is locked by a terraform %s still running on this machine (PID %d, started %s), "+
			"probably in another meroku window; let it finish or stop it, then deploy again",
			e.Env, lockOperation(lock), h.PID, lock.Created)
	case h.Liveness != lockDead && h.ThisMachine:
		return fmt.Errorf("%s's state is locked by a terraform %s started %s by %s on this machine, and meroku could not check "+
			"whether it has ended (the search for terraform processes failed), so the lock stays; "+
			"if that run has ended, release it with: %s",
			e.Env, lockOperation(lock), lock.Created, lock.Who, report.UnlockCommand)
	case h.Liveness != lockDead:
		return fmt.Errorf("%s's state is locked by a terraform %s started %s by %s on another machine; "+
			"if that run has ended, release it with: %s",
			e.Env, lockOperation(lock), lock.Created, lock.Who, report.UnlockCommand)
	}

	// Read again just before deleting, so a run that took the lock in between
	// keeps it.
	again, held, err := stateLockReader(ctx, e)
	if err != nil || !held || again.ID != lock.ID {
		return nil
	}
	if err := stateLockRemover(ctx, e, again.ETag); err != nil {
		if errors.Is(err, errStateLockChanged) {
			// Another run replaced the lock after the re-read; it keeps it.
			return nil
		}
		return fmt.Errorf("releasing the stale state lock %s: %w", lock.ID, err)
	}
	fmt.Printf("🔓 Released a state lock left by %s started %s that is no longer running\n",
		lockRunName(lock), lock.Created)
	return nil
}

// lockRunName names the run behind a lock: "meroku terraform upgrade" or
// "a terraform <operation>".
func lockRunName(l stateLock) string {
	if isMerokuLock(l) {
		return "a " + merokuLockOperation
	}
	return "a terraform " + lockOperation(l)
}

func lockOperation(l stateLock) string {
	if op := strings.TrimPrefix(strings.ToLower(l.Operation), "operationtype"); op != "" {
		return op
	}
	return "run"
}
