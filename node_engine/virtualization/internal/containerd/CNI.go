package containerd

import (
	"context"
	"errors"
	"fmt"

	ctd "github.com/containerd/containerd"
	"github.com/containerd/containerd/errdefs"
	"github.com/containernetworking/cni/pkg/types"
)

type cniAttachment interface {
	Add(context.Context) (types.Result, error)
	Del(context.Context) error
}

// startContainerWithCNI attaches after task creation and before starting the
// task. If network setup or task start fails, it tries to remove the
// attachment before returning. A failed ADD can leave an attachment behind.
//
// On success, it returns the cleanup function for when the task exits or is
// stopped.
func startContainerWithCNI(ctx context.Context, attachment cniAttachment, start func(context.Context) error) (func() error, error) {
	detach := func() error {
		if err := attachment.Del(context.WithoutCancel(ctx)); err != nil {
			return fmt.Errorf("CNI DEL failed: %w", err)
		}
		return nil
	}
	if _, err := attachment.Add(ctx); err != nil {
		return nil, errors.Join(fmt.Errorf("CNI ADD failed: %w", err), detach())
	}
	if err := start(ctx); err != nil {
		return nil, errors.Join(fmt.Errorf("containerd task start failed: %w", err), detach())
	}
	return detach, nil
}

// removeCNITask stops and deletes the task, then removes the container and its
// snapshot so the same instance can be deployed again.
// The caller handles any CNI network cleanup first.
func removeCNITask(ctx context.Context, task ctd.Task, container ctd.Container) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), CLEANUP_TIMEOUT)
	defer cancel()
	if _, err := task.Delete(ctx, ctd.WithProcessKill); err != nil && !errdefs.IsNotFound(err) {
		return fmt.Errorf("delete containerd task: %w", err)
	}
	if err := container.Delete(ctx, ctd.WithSnapshotCleanup); err != nil && !errdefs.IsNotFound(err) {
		return fmt.Errorf("delete container and snapshot: %w", err)
	}
	return nil
}
