package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
)

func stubStateLock(t *testing.T, lock *stateLock, pids []int) *int {
	t.Helper()
	prevRead, prevRemove, prevProcs := stateLockReader, stateLockRemover, terraformProcessesIn
	t.Cleanup(func() { stateLockReader, stateLockRemover, terraformProcessesIn = prevRead, prevRemove, prevProcs })
	removed := 0
	stateLockReader = func(context.Context, Env) (stateLock, bool, error) {
		if lock == nil || removed > 0 {
			return stateLock{}, false, nil
		}
		return *lock, true, nil
	}
	stateLockRemover = func(context.Context, Env, string) error { removed++; return nil }
	terraformProcessesIn = func(string) ([]int, bool) { return pids, true }
	return &removed
}

var lockEnv = Env{Env: "prod", StateBucket: "bucket", StateFile: "state.tfstate"}

func TestStaleLockFromThisMachineIsReleased(t *testing.T) {
	host, _ := os.Hostname()
	removed := stubStateLock(t, &stateLock{ID: "abc", Operation: "OperationTypeApply", Who: "jack@" + host}, nil)
	if err := clearStaleStateLock(context.Background(), lockEnv); err != nil {
		t.Fatal(err)
	}
	if *removed != 1 {
		t.Error("a lock whose run is gone must be released")
	}
}

func TestLockOfARunningTerraformIsKept(t *testing.T) {
	host, _ := os.Hostname()
	removed := stubStateLock(t, &stateLock{ID: "abc", Operation: "OperationTypeApply", Who: "jack@" + host}, []int{4242})
	err := clearStaleStateLock(context.Background(), lockEnv)
	if err == nil || !strings.Contains(err.Error(), "4242") || *removed != 0 {
		t.Errorf("err=%v removed=%d, want the deploy stopped and the lock kept", err, *removed)
	}
}

func TestLockFromAnotherMachineIsKept(t *testing.T) {
	removed := stubStateLock(t, &stateLock{ID: "abc", Who: "ci@build-runner-7"}, nil)
	err := clearStaleStateLock(context.Background(), lockEnv)
	if err == nil || !strings.Contains(err.Error(), "force-unlock abc") || *removed != 0 {
		t.Errorf("err=%v removed=%d, want the deploy stopped and the lock kept", err, *removed)
	}
}

func TestNoLockIsNothingToDo(t *testing.T) {
	removed := stubStateLock(t, nil, nil)
	if err := clearStaleStateLock(context.Background(), lockEnv); err != nil || *removed != 0 {
		t.Errorf("err=%v removed=%d", err, *removed)
	}
}

// Under its own lock meroku runs Terraform with -lock=false, and that Terraform
// can outlive it.
func TestLockOfAMerokuThatIsGoneIsKept(t *testing.T) {
	host, _ := os.Hostname()
	prev := processCommandName
	t.Cleanup(func() { processCommandName = prev })
	processCommandName = func(int) (string, string, int, error) { return "", "", 1, nil }

	for _, operation := range []string{neonLockOperation, merokuLockOperation} {
		lock := &stateLock{ID: "abc", Operation: operation, Who: "someone@" + host, Info: merokuLockInfo(4242, host, "meroku")}
		removed := stubStateLock(t, lock, nil)
		if h := findLockHolder(*lock, "/env/prod"); !h.Gone || h.Liveness != lockUnknown || h.PID != 0 {
			t.Errorf("%s: holder %+v, want one that is gone and not called dead", operation, h)
		}
		err := clearStaleStateLock(context.Background(), lockEnv)
		if err == nil || !strings.Contains(err.Error(), "force-unlock abc") || *removed != 0 {
			t.Errorf("%s: err=%v removed=%d, want the deploy stopped and the lock kept", operation, err, *removed)
		}
	}
}

func TestStateLockReader(t *testing.T) {
	var status int
	var code string
	localAWS(t, func(w http.ResponseWriter, r *http.Request) {
		if status == http.StatusOK {
			w.Header().Set("ETag", "\"1\"")
			fmt.Fprint(w, `{"ID":"abc","Operation":"OperationTypeApply"}`)
			return
		}
		w.WriteHeader(status)
		fmt.Fprintf(w, "<Error><Code>%s</Code></Error>", code)
	})
	e := lockEnv
	e.AWSProfile, e.Region = "example", "eu-west-1"
	for _, tc := range []struct {
		status       int
		code         string
		held, failed bool
	}{
		{200, "", true, false},
		{404, "NoSuchKey", false, false},
		{404, "NoSuchBucket", false, false},
		{403, "AccessDenied", false, true},
	} {
		status, code = tc.status, tc.code
		_, held, err := stateLockReader(context.Background(), e)
		if held != tc.held || (err != nil) != tc.failed {
			t.Errorf("%d %s: held=%v err=%v", tc.status, tc.code, held, err)
		}
	}
}
