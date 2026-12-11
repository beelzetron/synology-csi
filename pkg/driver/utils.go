/*
Copyright 2021 Synology Inc.

Copyright 2017 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package driver

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/kubernetes-csi/csi-lib-utils/protosanitizer"
	log "github.com/sirupsen/logrus"
	"google.golang.org/grpc"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/mount-utils"
	"k8s.io/utils/exec"
)

func ParseEndpoint(ep string) (string, string, error) {
	if strings.HasPrefix(strings.ToLower(ep), "unix://") || strings.HasPrefix(strings.ToLower(ep), "tcp://") {
		s := strings.SplitN(ep, "://", 2)
		if s[1] != "" {
			return s[0], s[1], nil
		}
	}
	return "", "", fmt.Errorf("Invalid endpoint: %v", ep)
}

func NewControllerServer(d *Driver) *controllerServer {
	return &controllerServer{
		Driver:     d,
		dsmService: d.DsmService,
	}
}

func getK8sClient() clientset.Interface {
	if cfg, err := rest.InClusterConfig(); err == nil {
		client, err := clientset.NewForConfig(cfg)
		if err == nil {
			return client
		}
		log.Errorf("in-cluster REST config present but NewForConfig failed: %v", err)
	}

	loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
	kubeCfg := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loadingRules, &clientcmd.ConfigOverrides{})
	var kubeErr error
	cfg, err := kubeCfg.ClientConfig()
	if err == nil {
		client, err := clientset.NewForConfig(cfg)
		if err == nil {
			return client
		}
		kubeErr = err
	} else {
		kubeErr = err
	}

	if testing.Testing() {
		log.Warnf("No usable Kubernetes client (%v); using fake clientset for tests", kubeErr)
		return fake.NewSimpleClientset(&v1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "synology-csi-test-node"},
			Status: v1.NodeStatus{
				Addresses: []v1.NodeAddress{{Type: v1.NodeInternalIP, Address: "127.0.0.1"}},
			},
		})
	}

	log.Fatalf("Failed to configure Kubernetes client: %v", kubeErr)
	return nil
}

func NewNodeServer(d *Driver) *nodeServer {
	ns := &nodeServer{
		Driver:     d,
		dsmService: d.DsmService,
		Mounter: &mount.SafeFormatAndMount{
			Interface: mount.New(""),
			Exec:      exec.New(),
		},
		Initiator: &initiatorDriver{
			chapUser:     "",
			chapPassword: "",
			tools:        d.tools,
		},
		Client:    getK8sClient(),
		tools:     d.tools,
		pathLocks: newPathLockSet(),
	}

	// Clean up stale open-iscsi node records for Synology CSI targets left by
	// older driver versions: without this they replay as automatic logins on
	// iscsid restarts and node boots. Runs in the background so plugin
	// registration is never delayed; on the controller pod (no sessions and no
	// iscsi DB) it is a no-op.
	go ns.Initiator.sweepStaleISCSINodeRecords()

	return ns
}

func NewIdentityServer(d *Driver) *identityServer {
	return &identityServer{
		Driver: d,
	}
}

func NewVolumeCapabilityAccessMode(mode csi.VolumeCapability_AccessMode_Mode) *csi.VolumeCapability_AccessMode {
	return &csi.VolumeCapability_AccessMode{Mode: mode}
}

func NewControllerServiceCapability(cap csi.ControllerServiceCapability_RPC_Type) *csi.ControllerServiceCapability {
	return &csi.ControllerServiceCapability{
		Type: &csi.ControllerServiceCapability_Rpc{
			Rpc: &csi.ControllerServiceCapability_RPC{
				Type: cap,
			},
		},
	}
}

func NewNodeServiceCapability(cap csi.NodeServiceCapability_RPC_Type) *csi.NodeServiceCapability {
	return &csi.NodeServiceCapability{
		Type: &csi.NodeServiceCapability_Rpc{
			Rpc: &csi.NodeServiceCapability_RPC{
				Type: cap,
			},
		},
	}
}

func RunControllerandNodePublishServer(endpoint string, d *Driver, cs csi.ControllerServer, ns csi.NodeServer) NonBlockingGRPCServer {
	ids := NewIdentityServer(d)

	s := NewNonBlockingGRPCServer()
	s.Start(endpoint, ids, cs, ns)
	return s
}

func logGRPC(ctx context.Context, req interface{}, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (interface{}, error) {
	log.Infof("GRPC call: %s", info.FullMethod)
	log.Debugf("GRPC request: %s", protosanitizer.StripSecrets(req))
	resp, err := handler(ctx, req)
	if err != nil {
		log.Errorf("GRPC error: %v", err)
	} else {
		log.Debugf("GRPC response: %s", protosanitizer.StripSecrets(resp))
	}
	return resp, err
}
