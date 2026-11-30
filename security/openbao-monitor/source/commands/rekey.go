//
// Copyright (c) 2026 Wind River Systems, Inc.
//
// SPDX-License-Identifier: Apache-2.0
//

package baoCommands

import (
	"errors"
	"fmt"
	"log/slog"

	clientapi "github.com/openbao/openbao/api/v2"
	"github.com/pingcap/failpoint"
	"github.com/spf13/cobra"
	baoConfig "opendev.org/starlingx/utilities/openbao-monitor/config"
	"opendev.org/starlingx/utilities/openbao-monitor/rekey"
)

// rekey command flags
var rekeyShares int
var rekeyThreshold int

var rekeyCmd = &cobra.Command{
	Use:   "rekey DNSHost",
	Short: "Initiate and drive a full rekey operation",
	Long: `Initiate a rekey operation on the specified OpenBao server.
This generates new unseal key shards and stores them as a new immutable
generation secret in Kubernetes. The previous generation secret is retained.

Requires --k8s flag since the new generation secret must be stored in Kubernetes.`,
	Args:              cobra.ExactArgs(1),
	PersistentPreRunE: setupCmd,
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		host := args[0]

		slog.Debug("Action: rekey", "host", host)

		if !useK8sConfig {
			return fmt.Errorf("rekey requires --k8s flag to be set (generation secrets are stored in Kubernetes)")
		}

		// Create a client for the target host
		newClient, err := globalConfig.SetupClient(host)
		if err != nil {
			return fmt.Errorf("failed to setup client for host %s: %w", host, err)
		}

		// Check server health before proceeding
		healthResult, err := checkHealth(host, newClient)
		if err != nil {
			return fmt.Errorf("failed to check health on host %s: %w", host, err)
		}

		if !healthResult.Initialized {
			return fmt.Errorf("server on host %s is not initialized; cannot rekey an uninitialized server", host)
		}

		if healthResult.Sealed {
			return fmt.Errorf("server on host %s is sealed; unseal the server before attempting rekey", host)
		}

		// Discover the current generation if not already set
		if globalConfig.CurrentKeySecret == "" {
			if err := DiscoverCurrentGeneration(&globalConfig, nil); err != nil {
				return fmt.Errorf("failed to discover current generation: %w", err)
			}
			if globalConfig.CurrentKeySecret == "" {
				return fmt.Errorf("no generation secrets found; server must be initialized first")
			}
		}

		// Load the current generation secret to ensure we have keys available
		currentGeneration, err := globalConfig.LoadGenerationSecret(globalConfig.CurrentKeySecret)
		if err != nil {
			return fmt.Errorf("failed to load current generation secret: %w", err)
		}

		globalConfig.SetLoadedGenerationSecret(currentGeneration)

		// The openbao client's Sys() satisfies the rekey.SysAPI interface
		sys := newClient.Sys()

		// Clear any rekey left on the server by an earlier run. The rekey
		// process proper is created by StartAndSubmitRekey.
		cleaner := &rekey.RekeyProcess{Config: &globalConfig}
		inProgress, err := cleaner.CheckInProgress(sys)
		if err != nil {
			return fmt.Errorf("failed to check rekey status: %w", err)
		}
		if inProgress {
			if err := cleaner.CancelAndConfirm(sys); err != nil {
				return fmt.Errorf("did not cancel in-progress rekey: %w", err)
			}
			slog.Info("In-progress rekey canceled", "host", host)
		}

		slog.Info("Initiating rekey", "host", host, "shares", rekeyShares, "threshold", rekeyThreshold)

		proc, response, err := StartAndSubmitRekey(&globalConfig, sys, rekeyShares, rekeyThreshold)
		if err != nil {
			return err
		}

		// Failpoint 1: Rekey: After Shards Submitted, Before K8s Store
		// Simulates: crash after shards obtained from server, before K8s secret creation
		failpoint.Inject("fp_rekey_after_shards_before_store", func() {
			slog.Warn("Failpoint triggered: fp_rekey_after_shards_before_store")
			failpoint.Return(fmt.Errorf("failpoint: rekey after shards before store"))
		})

		// Step 3: Store the result as a new generation secret — retry on transient
		// failures. The keys exist only in the RekeyUpdateResponse; losing them
		// means the rekey is unrecoverable.
		slog.Info("Storing new generation secret")

		if err := proc.StoreResultWithRetry(response, 3); err != nil {
			if cancelErr := proc.CancelInProgress(sys); cancelErr != nil {
				return fmt.Errorf("rekey store failed (%v) and cancellation also failed: %w", err, cancelErr)
			}
			return fmt.Errorf("rekey cancelled: %w", err)
		}

		// Failpoint 3: After Pointer Updated, Before Verification
		// Simulates: crash after all data persisted, pointer updated, before verification
		failpoint.Inject("fp_rekey_after_pointer_before_verify", func() {
			slog.Warn("Failpoint triggered: fp_rekey_after_pointer_before_verify")
			failpoint.Return(fmt.Errorf("failpoint: rekey after pointer before verify"))
		})

		// Step 4: Verify the rekey (confirms we received correct keys)
		if !response.VerificationRequired {
			return fmt.Errorf("rekey did not require verification, but should have")
		}
		slog.Info("Verifying rekey with new keys")
		if err := proc.VerifyWithServer(sys, response); err != nil {
			return fmt.Errorf("rekey verification failed: %w", err)
		}

		// Advance the pointer after verification (which applies the new key on
		// the server). A crash here leaves the pointer on a stale generation;
		// recovery is by rediscovery on unseal failure, not by trusting it.
		if err := globalConfig.ActivateGeneration(proc.StoredGenName, nil); err != nil {
			return fmt.Errorf("rekey verified but failed to advance current key pointer to %q: %w",
				proc.StoredGenName, err)
		}

		slog.Info("Rekey operation completed successfully",
			"host", host,
			"newGeneration", proc.StoredGenName)
		return nil
	},
	PersistentPostRunE: cleanCmd,
}

// rekeyCandidates lists the generations whose keys may be live on the server:
// the current pointer first, then any newer generations, newest first. A
// newer generation is live when a crash left the pointer behind a rekey the
// server already applied.
func rekeyCandidates(cfg *baoConfig.MonitorConfig) ([]string, error) {
	current := cfg.GetCurrentKeySecret()
	gens, err := cfg.ListGenerationSecrets()
	if err != nil {
		return nil, fmt.Errorf("failed to list generation secrets: %w", err)
	}
	candidates := []string{current}
	for i := len(gens) - 1; i >= 0 && gens[i] != current; i-- {
		candidates = append(candidates, gens[i])
	}
	return candidates, nil
}

// StartAndSubmitRekey initiates a rekey and submits shards from the current
// generation. If the server rejects the keys on the final shard, it retries
// with each newer generation, and repairs the current key pointer to the one
// the server accepts. Other failures stop the run. On success the server rekey
// is waiting for verification, and the returned process holds the nonce for it.
func StartAndSubmitRekey(cfg *baoConfig.MonitorConfig, sys rekey.SysAPI, shares, threshold int) (*rekey.RekeyProcess, *clientapi.RekeyUpdateResponse, error) {
	candidates, err := rekeyCandidates(cfg)
	if err != nil {
		return nil, nil, err
	}
	pointer := candidates[0]
	var rejections []error

	for _, name := range candidates {
		proc := &rekey.RekeyProcess{
			Config:           cfg,
			State:            rekey.StateIdle,
			NewShares:        shares,
			Threshold:        threshold,
			SourceGeneration: name,
		}
		if err := proc.Start(sys); err != nil {
			return nil, nil, fmt.Errorf("failed to initiate rekey: %w", err)
		}

		slog.Info("Submitting unseal key shards for rekey", "generation", name)
		response, err := proc.SubmitShards(sys)
		if errors.Is(err, rekey.ErrKeysRejected) {
			slog.Warn("Server did not accept the keys of this generation", "generation", name, "err", err)
			rejections = append(rejections, err)
			continue
		}
		if err != nil {
			return nil, nil, fmt.Errorf("failed to submit shards during rekey: %w", err)
		}

		if name != pointer {
			if err := cfg.ActivateGeneration(name, nil); err != nil {
				if cancelErr := proc.CancelInProgress(sys); cancelErr != nil {
					return nil, nil, fmt.Errorf("pointer repair to %q failed (%v) and cancellation also failed: %w", name, err, cancelErr)
				}
				return nil, nil, fmt.Errorf("rekey cancelled: failed to repair current key pointer to %q: %w", name, err)
			}
			slog.Warn("Repaired stale current key pointer", "from", pointer, "to", name)
		}
		return proc, response, nil
	}

	return nil, nil, fmt.Errorf("server accepted the keys of none of the candidate generations: %w", errors.Join(rejections...))
}

var rekeyStatusCmd = &cobra.Command{
	Use:   "status DNSHost",
	Short: "Check if a rekey operation is in progress",
	Long:  `Query the specified OpenBao server to determine if a rekey operation is currently in progress.`,
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		host := args[0]

		slog.Debug("Action: rekey status", "host", host)

		// Create a client for the target host
		newClient, err := globalConfig.SetupClient(host)
		if err != nil {
			return fmt.Errorf("failed to setup client for host %s: %w", host, err)
		}

		// Check server health
		healthResult, err := checkHealth(host, newClient)
		if err != nil {
			return fmt.Errorf("failed to check health on host %s: %w", host, err)
		}

		if !healthResult.Initialized {
			return fmt.Errorf("server on host %s is not initialized", host)
		}

		if healthResult.Sealed {
			return fmt.Errorf("server on host %s is sealed; cannot check rekey status", host)
		}

		// Use the rekey process to check status
		proc := &rekey.RekeyProcess{
			State: rekey.StateIdle,
		}

		sys := newClient.Sys()
		inProgress, err := proc.CheckInProgress(sys)
		if err != nil {
			return fmt.Errorf("failed to check rekey status: %w", err)
		}

		if inProgress {
			fmt.Printf("Rekey is IN PROGRESS on host %s\n", host)
		} else {
			fmt.Printf("No rekey in progress on host %s\n", host)
		}

		return nil
	},
}

func init() {
	rekeyCmd.Flags().IntVar(&rekeyShares, "shares", 5,
		"Number of key shares to generate during rekey")
	rekeyCmd.Flags().IntVar(&rekeyThreshold, "threshold", 3,
		"Number of key shares required to unseal after rekey")

	rekeyCmd.AddCommand(rekeyStatusCmd)
	RootCmd.AddCommand(rekeyCmd)
}
