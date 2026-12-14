package components

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/openshift/microshift/pkg/config/lvmd"
)

const (
	runtimeCfgPollInterval = 50 * time.Millisecond
	runtimeCfgPollTimeout  = 5 * time.Second
	runtimeCfgSettleDelay  = 500 * time.Millisecond
)

func TestLoadCSIPluginConfigReloadsChangeDuringStartup(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	userPath := filepath.Join(t.TempDir(), "lvmd.yaml")
	runtimePath := filepath.Join(t.TempDir(), "lvmd.yaml")
	defaultConfig := &lvmd.Lvmd{SocketName: "/run/lvmd/default.sock"}
	userConfig := &lvmd.Lvmd{SocketName: "/run/lvmd/user.sock"}

	loadDefault := func() (*lvmd.Lvmd, error) {
		// Create the file after startup has already checked that it is absent.
		return defaultConfig, lvmd.SaveLvmdConfigToFile(userConfig, userPath)
	}

	initial, err := loadCSIPluginConfig(ctx, userPath, runtimePath, loadDefault)
	if err != nil {
		t.Fatalf("Failed to load initial LVMD config: %v", err)
	}
	if initial.SocketName != defaultConfig.SocketName {
		t.Fatalf("Initial socket name = %q, want %q", initial.SocketName, defaultConfig.SocketName)
	}
	waitForRuntimeCfg(t, runtimePath, userConfig)
}

func TestLoadCSIPluginConfigReturnsInitialLoadError(t *testing.T) {
	userPath := filepath.Join(t.TempDir(), "lvmd.yaml")
	runtimePath := filepath.Join(t.TempDir(), "lvmd.yaml")
	staleConfig := &lvmd.Lvmd{SocketName: "/run/lvmd/stale.sock"}
	if err := lvmd.SaveLvmdConfigToFile(staleConfig, runtimePath); err != nil {
		t.Fatalf("Failed to write stale runtime config: %v", err)
	}

	loadErr := errors.New("failed to discover volume groups")
	loadDefault := func() (*lvmd.Lvmd, error) { return nil, loadErr }
	if _, err := loadCSIPluginConfig(t.Context(), userPath, runtimePath, loadDefault); !errors.Is(err, loadErr) {
		t.Fatalf("LVMD config load error = %v, want %v", err, loadErr)
	}
}

func waitForRuntimeCfg(t *testing.T, path string, expected *lvmd.Lvmd) {
	t.Helper()
	deadline := time.Now().Add(runtimeCfgPollTimeout)
	for {
		cfg, err := lvmd.NewLvmdConfigFromFile(path)
		if err == nil {
			cfg.Message = ""
			if reflect.DeepEqual(cfg, expected) {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("Runtime config %q did not match: got %+v, want %+v (read error: %v)", path, cfg, expected, err)
		}
		time.Sleep(runtimeCfgPollInterval)
	}
}

func Test_loadCSIPluginConfig(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	testUsrCfg := filepath.Join(t.TempDir(), "lvmd-usr.yaml")
	testRuntimeCfg := filepath.Join(t.TempDir(), "lvmd-runtime.yaml")
	testDefaultCfgLvmd := &lvmd.Lvmd{
		DeviceClasses: []*lvmd.DeviceClass{
			{
				Name:        "ssd",
				VolumeGroup: "imaginary-vg",
				Default:     true,
			},
		},
		SocketName: "the socket should not matter!",
	}

	readRuntimeCfgAfterSettle := func(t *testing.T) *lvmd.Lvmd {
		t.Helper()
		time.Sleep(runtimeCfgSettleDelay)
		cfg, err := lvmd.NewLvmdConfigFromFile(testRuntimeCfg)
		if err != nil {
			t.Fatalf("Failed to load runtime config: %v", err)
		}
		cfg.Message = ""
		return cfg
	}

	loadDefault := func() (*lvmd.Lvmd, error) {
		return testDefaultCfgLvmd, nil
	}

	t.Run("default config loading and runtime file init should work when no files exist", func(t *testing.T) {
		cfg, err := loadCSIPluginConfig(ctx, testUsrCfg, testRuntimeCfg, loadDefault)
		if err != nil {
			t.Fatalf("Failed to load csi plugin config: %v", err)
		}

		if !cfg.IsEnabled() {
			t.Fatalf("Expected csi plugin to be enabled")
		}
		if len(cfg.SocketName) == 0 {
			t.Fatalf("Expected socket name to be set")
		}

		if _, err := os.Stat(testRuntimeCfg); err != nil {
			t.Fatalf("Failed to open runtime config file: %v", err)
		}

		waitForRuntimeCfg(t, testRuntimeCfg, testDefaultCfgLvmd)
	})

	var usrLvmd *lvmd.Lvmd
	t.Run("user config loading", func(t *testing.T) {
		usrLvmd = &lvmd.Lvmd{
			DeviceClasses: []*lvmd.DeviceClass{
				{
					Name:        "ssd",
					VolumeGroup: "imaginary-vg",
					Default:     true,
				},
				{
					Name:        "hdd",
					VolumeGroup: "user-vg",
					Default:     false,
				},
			},
			SocketName: "the socket should not matter!",
		}

		if err := lvmd.SaveLvmdConfigToFile(usrLvmd, testUsrCfg); err != nil {
			t.Fatalf("Failed to save user config: %v", err)
		}

		waitForRuntimeCfg(t, testRuntimeCfg, usrLvmd)

		t.Run("making the user config read-only should not affect the watch", func(t *testing.T) {
			if err := os.Chmod(testUsrCfg, 0400); err != nil {
				t.Fatalf("Failed to change user config permissions: %v", err)
			}

			runtimeLvmd := readRuntimeCfgAfterSettle(t)
			if !reflect.DeepEqual(runtimeLvmd, usrLvmd) {
				t.Fatalf("Expected runtime config to match user config")
			}

			if err := os.Chmod(testUsrCfg, 0600); err != nil {
				t.Fatalf("Failed to change user config permissions: %v", err)
			}
		})

		t.Run("user config update should trigger a reload", func(t *testing.T) {
			usrLvmd.DeviceClasses[1].Default = true
			usrLvmd.DeviceClasses[0].Default = false

			if err := lvmd.SaveLvmdConfigToFile(usrLvmd, testUsrCfg); err != nil {
				t.Fatalf("Failed to save user config: %v", err)
			}

			waitForRuntimeCfg(t, testRuntimeCfg, usrLvmd)
		})
	})

	t.Run("user config deletion should trigger a reload to defaults", func(t *testing.T) {
		if err := os.Remove(testUsrCfg); err != nil {
			t.Fatalf("Failed to remove user config: %v", err)
		}
		waitForRuntimeCfg(t, testRuntimeCfg, testDefaultCfgLvmd)
	})

	t.Run("user config watch should be stopped after shutdown", func(t *testing.T) {
		cancel()

		usrLvmd.SocketName = "new-socket-name-after-shutdown"
		if err := lvmd.SaveLvmdConfigToFile(usrLvmd, testUsrCfg); err != nil {
			t.Fatalf("Failed to save user config after watch shutdown: %v", err)
		}

		runtimeLvmd := readRuntimeCfgAfterSettle(t)
		if !reflect.DeepEqual(runtimeLvmd, testDefaultCfgLvmd) {
			t.Fatalf("Expected runtime config to keep its defaults after watch shutdown")
		}
	})
}
