// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/athNdev/carbon-panel/internal/config"
	"github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"gorm.io/gorm"
)

// newNodeFileStore opens a database file, in which a second connection waits for
// a writer. In the shared in-memory database it would fail at once.
func newNodeFileStore(t *testing.T) *db.Store {
	t.Helper()
	store, err := db.NewSQLiteStore(&config.Config{Database: config.DatabaseConfig{
		Path: filepath.Join(t.TempDir(), "nodes.db"), AutoMigrate: true,
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// TestNodeEditChecksTheAddressWithoutTheLock: the check of a new address can ask
// a name server, and other writes must not wait for the answer.
func TestNodeEditChecksTheAddressWithoutTheLock(t *testing.T) {
	store := newNodeFileStore(t)
	svc := NewNodeService(store, nil, logger.New())
	node := createTLSNodeFixture(t, svc)
	asked, orig := false, lookupNodeHostIP
	t.Cleanup(func() { lookupNodeHostIP = orig })
	lookupNodeHostIP = func(string) ([]net.IP, error) {
		asked = true
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := store.RevokeNodeEnrollment(ctx, node.Id); err != nil {
			t.Errorf("write during the lookup: %v", err)
		}
		return []net.IP{net.ParseIP("192.0.2.30")}, nil
	}
	// The node form sends the address with each edit. One that is already stored
	// is not checked again, so a rule or a name server cannot block other edits.
	for _, isNew := range []bool{true, false} {
		asked = false
		if _, err := svc.UpdateNode(context.Background(), connect.NewRequest(&v1.UpdateNodeRequest{Id: node.Id, Host: strPtr("tcp://node.example:2376")})); err != nil {
			t.Fatal(err)
		}
		if asked != isNew {
			t.Fatalf("new address %v: checked %v", isNew, asked)
		}
	}
}

// TestNodeWritesThatOverlapKeepEachOther starts a second write of a node after
// each read that the first one makes of the row. Whether the second write goes
// first or has to wait, both have to be in the row at the end.
func TestNodeWritesThatOverlapKeepEachOther(t *testing.T) {
	const newHost = "tcp://192.0.2.20:2376"
	type write struct {
		name     string
		run      func(ctx context.Context, svc *NodeService, id string) error
		endpoint int64 // how much it adds to the endpoint generation
		kept     func(node *db.Node) bool
	}
	edit := func(req *v1.UpdateNodeRequest) func(context.Context, *NodeService, string) error {
		return func(ctx context.Context, svc *NodeService, id string) error {
			_, err := svc.UpdateNode(ctx, connect.NewRequest(&v1.UpdateNodeRequest{Id: id, MaxServers: req.MaxServers, Host: req.Host}))
			return err
		}
	}
	limits := write{name: "limits", run: edit(&v1.UpdateNodeRequest{MaxServers: int32Ptr(7)}),
		kept: func(n *db.Node) bool { return n.MaxServers == 7 }}
	address := write{name: "address", run: edit(&v1.UpdateNodeRequest{Host: strPtr(newHost)}), endpoint: 1,
		kept: func(n *db.Node) bool { return n.Host == newHost }}
	clearTLS := write{name: "TLS clear", endpoint: 1, run: func(ctx context.Context, svc *NodeService, id string) error {
		return svc.ClearNodeTLSCredentials(ctx, id, NodeTLSClearAction{OperatorID: "op", OperatorCanUpdateNode: true,
			TargetNodeName: "tls-secret-node", ConfirmationPhrase: NodeTLSClearConfirmationPhrase})
	}, kept: func(n *db.Node) bool { return n.TLSCACert == "" && n.TLSCert == "" && n.TLSKey == "" }}
	revoke := write{name: "enrollment revoked", run: func(ctx context.Context, svc *NodeService, id string) error {
		return svc.store.RevokeNodeEnrollment(ctx, id)
	}, kept: func(n *db.Node) bool { return n.EnrollmentState == db.NodeEnrollmentStateRevoked }}
	remove := write{name: "deleted", run: func(ctx context.Context, svc *NodeService, id string) error {
		return svc.store.DeleteNode(ctx, id)
	}, kept: func(n *db.Node) bool { return n == nil }}

	for _, first := range []write{limits, address, clearTLS} {
		for _, second := range []write{limits, address, clearTLS, revoke, remove} {
			if first.name == second.name {
				continue
			}
			for afterRead := int32(1); afterRead <= 3; afterRead++ {
				t.Run(fmt.Sprintf("%s, %s after read %d", first.name, second.name, afterRead), func(t *testing.T) {
					ctx := context.Background()
					store := newNodeFileStore(t)
					svc := NewNodeService(store, nil, logger.New())
					node := createTLSNodeFixture(t, svc)
					before, err := store.GetNode(ctx, node.Id)
					if err != nil {
						t.Fatal(err)
					}

					var reads atomic.Int32
					secondDone := make(chan error, 1)
					if err := store.DB().Callback().Query().After("gorm:query").Register("test:overlap", func(tx *gorm.DB) {
						if tx.Statement.Table != "nodes" || reads.Add(1) != afterRead {
							return
						}
						finished := make(chan struct{})
						go func() {
							defer close(finished)
							secondDone <- second.run(ctx, svc, node.Id)
						}()
						if afterRead == 1 {
							// The first write holds nothing yet, so the second one goes first.
							select {
							case <-finished:
							case <-time.After(time.Minute):
								t.Error("the second write did not end while nothing held it")
							}
							return
						}
						select {
						case <-finished:
						case <-time.After(300 * time.Millisecond): // it waits for the first write
						}
					}); err != nil {
						t.Fatal(err)
					}
					firstErr := first.run(ctx, svc, node.Id)
					if reads.Load() < afterRead {
						t.Fatalf("the first write read the node %d times", reads.Load())
					}
					if err := <-secondDone; err != nil {
						t.Fatalf("second write: %v", err)
					}

					got, err := store.GetNode(ctx, node.Id)
					if second.name == remove.name {
						if !errors.Is(err, db.ErrNodeNotFound) {
							t.Fatalf("the first write brought the node back: %+v, %v", got, err)
						}
						// Only a delete that went first can refuse the other write.
						refused := connect.CodeOf(firstErr) == connect.CodeNotFound || errors.Is(firstErr, ErrNodeTLSClearRefused)
						if afterRead == 1 && !refused || afterRead > 1 && firstErr != nil {
							t.Fatalf("first write = %v", firstErr)
						}
						return
					}
					if err != nil || firstErr != nil {
						t.Fatalf("first write: %v, read: %v", firstErr, err)
					}
					if !first.kept(got) || !second.kept(got) {
						t.Errorf("a write was undone: first kept %v, second kept %v: %+v", first.kept(got), second.kept(got), got)
					}
					if want := before.EndpointGeneration + first.endpoint + second.endpoint; got.EndpointGeneration != want {
						t.Errorf("endpoint generation = %d, want %d", got.EndpointGeneration, want)
					}
				})
			}
		}
	}
}
