package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"os"

	"go.kenn.io/kit/atomicfile"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/version"
)

type preparedUpgradeListener struct {
	listener  net.Listener
	endpoint  daemon.DaemonEndpoint
	activated bool
	cleaned   int
	upgrade   *daemon.UpgradeServer
}

type stageResult struct {
	file *atomicfile.File
	err  error
}

var (
	errUpgradeStopped     = errors.New("database upgrade stopped")
	stageDatabaseUpgrade  = storage.StageUpgrade
	commitDatabaseUpgrade = (*atomicfile.File).Commit
)

func upgradeBeforeOpen(ctx context.Context, signals <-chan os.Signal, path string, cfg *config.Config, webDevOrigin string) (_ *preparedUpgradeListener, err error) {
	needed, err := storage.NeedsStagedUpgrade(ctx, path)
	if err != nil || !needed {
		return nil, err
	}
	cleaned := 0
	onCleanup := func(count int) { cleaned += count }
	listener, ep, activated, err := daemon.PrepareUpgradeListener(ctx, cfg, onCleanup)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = listener.Close()
		}
	}()
	source, err := storage.OpenUpgradeSource(ctx, path)
	if err != nil {
		return nil, err
	}
	defer func() {
		if source != nil {
			err = errors.Join(err, source.Close())
		}
	}()
	fingerprint, err := storage.FingerprintUpgradeSource(path)
	if err != nil {
		return nil, err
	}
	server, err := daemon.StartUpgradeServer(listener, ep, cfg, source, webDevOrigin)
	if err != nil {
		return nil, err
	}
	if err := daemon.WriteRuntime(ep, nil, version.Version, server.BrowserRuntime()); err != nil {
		_ = server.Drain(context.WithoutCancel(ctx))
		return nil, err
	}
	defer func() {
		if err != nil {
			if drainErr := server.Drain(context.WithoutCancel(ctx)); drainErr != nil {
				err = errors.Join(err, drainErr)
			}
			daemon.RemoveRuntimeForPID(os.Getpid())
		}
	}()
	stageCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	result := make(chan stageResult, 1)
	go func() { file, err := stageDatabaseUpgrade(stageCtx, path, source); result <- stageResult{file, err} }()
	var staged stageResult
	stopped := false
	select {
	case staged = <-result:
	case <-signals:
		stopped = true
		cancel()
		staged = <-result
	case <-server.ShutdownRequested():
		stopped = true
		cancel()
		staged = <-result
	case <-ctx.Done():
		stopped = true
		cancel()
		staged = <-result
	}
	if staged.file != nil {
		defer func() {
			if abortErr := staged.file.Abort(); abortErr != nil {
				err = errors.Join(err, abortErr)
			}
		}()
	}
	sourceReadErr := server.CloseSource(ctx)
	if sourceReadErr != nil {
		return nil, sourceReadErr
	}
	closeErr := source.Close()
	source = nil
	if !stopped {
		select {
		case <-signals:
			stopped = true
		case <-server.ShutdownRequested():
			stopped = true
		case <-ctx.Done():
			stopped = true
		default:
		}
	}
	if stopped {
		if err := closeErr; err != nil {
			return nil, err
		}
		return nil, errUpgradeStopped
	}
	if err := errors.Join(staged.err, stageCtx.Err(), closeErr); err != nil {
		return nil, err
	}
	if err := daemon.RefuseRunningDaemon(ctx, ep, config.ClientAuth{Key: cfg.AuthKey, TLS: cfg.DaemonTLS}, os.Getpid(), onCleanup); err != nil {
		return nil, err
	}
	current, err := storage.FingerprintUpgradeSource(path)
	if err != nil {
		return nil, err
	}
	if !fingerprint.Equal(current) {
		return nil, fmt.Errorf("database changed during upgrade")
	}
	if err := storage.CheckpointUpgradeSource(ctx, path); err != nil {
		return nil, err
	}
	select {
	case <-signals:
		return nil, errUpgradeStopped
	case <-server.ShutdownRequested():
		return nil, errUpgradeStopped
	case <-ctx.Done():
		return nil, errUpgradeStopped
	default:
	}
	if err := commitDatabaseUpgrade(staged.file); err != nil {
		if !errors.Is(err, atomicfile.ErrPublished) {
			return nil, err
		}
		log.Printf("Database upgrade published: %v", err)
	}
	return &preparedUpgradeListener{listener: listener, endpoint: ep, activated: activated, cleaned: cleaned, upgrade: server}, nil
}
