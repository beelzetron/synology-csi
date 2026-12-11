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
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/SynologyOpenSource/synology-csi/pkg/models"
	"github.com/SynologyOpenSource/synology-csi/pkg/utils/hostexec"
	log "github.com/sirupsen/logrus"
	utilexec "k8s.io/utils/exec"
)

type initiatorDriver struct {
	chapUser     string
	chapPassword string
	tools        tools
}

type iscsiSession struct {
	Protocol string
	Id       int32
	Portal   string
	Iqn      string
	Name     string
}

const (
	ISCSIPort = 3260
)

type tools struct {
	executor hostexec.Executor
}

// NewTools creates a new tools wrapper for calling utilities with given executor
func NewTools(executor hostexec.Executor) tools {
	return tools{
		executor: executor,
	}
}

func (t *tools) iscsiadm(cmdArgs ...string) utilexec.Cmd {
	return t.executor.Command("iscsiadm", cmdArgs...)
}

// parseSessions takes the raw stdout from the `iscsiadm -m session` command and encodes it into an iSCSI session type
func parseSessions(lines string) []iscsiSession {
	entries := strings.Split(strings.TrimSpace(lines), "\n")
	r := strings.NewReplacer("[", "",
		"]", "")

	var sessions []iscsiSession
	for _, entry := range entries {
		e := strings.Fields(entry)
		if len(e) < 4 {
			continue
		}
		protocol := strings.Split(e[0], ":")[0]
		id := r.Replace(e[1])
		id64, _ := strconv.ParseInt(id, 10, 32)
		portal := strings.Split(e[2], ",")[0]

		_, iqnName, _ := strings.Cut(e[3], ":")

		s := iscsiSession{
			Protocol: protocol,
			Id:       int32(id64),
			Portal:   portal,
			Iqn:      e[3],
			Name:     iqnName,
		}
		sessions = append(sessions, s)
	}

	return sessions
}

func (t *tools) iscsiadm_session() []iscsiSession {
	cmd := t.iscsiadm("-m", "session")
	out, err := cmd.CombinedOutput()
	if err != nil {
		exitErr, ok := err.(utilexec.ExitError)
		if ok && exitErr.ExitStatus() == 21 { // iscsiadm: No active sessions
			log.Info("No active iscsi session found.")
		} else {
			log.Errorf("Failed to run iscsiadm session: %v", err)
		}
		return []iscsiSession{}
	}

	return parseSessions(string(out))
}

// iscsiadm_node_new creates a persistent node record for the target at the
// given portal without any discovery. Scoping the record to exactly the IQN
// being staged keeps the local iscsi DB free of login candidates for every
// other target the portal exports (a DSM without initiator ACLs returns them
// all to sendtargets discovery).
func (t *tools) iscsiadm_node_new(iqn, portal string) error {
	cmd := t.iscsiadm(
		"-m", "node",
		"--targetname", iqn,
		"--portal", portal,
		"--op", "new")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s (%v)", string(out), err)
	}
	return nil
}

func (t *tools) iscsiadm_login(iqn, portal string) error {
	cmd := t.iscsiadm(
		"-m", "node",
		"--targetname", iqn,
		"--portal", portal,
		"--login")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s (%v)", string(out), err)
	}
	return nil
}

func (t *tools) iscsiadm_update_node_startup(iqn, portal string) error {
	cmd := t.iscsiadm(
		"-m", "node",
		"--targetname", iqn,
		"--portal", portal,
		"--op", "update",
		"--name", "node.startup",
		"--value", "manual")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s (%v)", string(out), err)
	}
	return nil
}

func (t *tools) iscsiadm_logout(iqn string) error {
	cmd := t.iscsiadm(
		"-m", "node",
		"--targetname", iqn,
		"--logout")
	if _, err := cmd.CombinedOutput(); err != nil {
		return err
	}
	return nil
}

// iscsiadm_node_delete_all removes all persisted open-iscsi node records for the IQN
// (every discovered portal). Omitting --portal deletes all portals for that target.
func (t *tools) iscsiadm_node_delete_all(iqn string) error {
	cmd := t.iscsiadm(
		"-m", "node",
		"--targetname", iqn,
		"--op", "delete")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s (%v)", string(out), err)
	}
	return nil
}

func (t *tools) iscsiadm_rescan(iqn string) error {
	cmd := t.iscsiadm(
		"-m", "node",
		"--targetname", iqn,
		"-R")
	if _, err := cmd.CombinedOutput(); err != nil {
		return err
	}
	return nil
}

func (t *tools) hasSession(targetIqn string, portal string) bool {
	sessions := t.iscsiadm_session()

	for _, s := range sessions {
		if targetIqn == s.Iqn && (portal == s.Portal || portal == "") {
			return true
		}
	}

	return false
}

func (t *tools) listSessionsByIqn(targetIqn string) (matchedSessions []iscsiSession) {
	sessions := t.iscsiadm_session()

	for _, s := range sessions {
		if targetIqn == s.Iqn {
			matchedSessions = append(matchedSessions, s)
		}
	}

	return matchedSessions
}

// login brings the named target's session up on the given portal without
// sendtargets discovery. A discovery against a portal without initiator ACLs
// returns every target the DSM exports, and open-iscsi persists a node record
// with node.startup=automatic for each one; on iscsid restarts and node boots
// those records replay as logins and saturate the array's per-target session
// limit. Instead, a node record is created for exactly this target and kept
// node.startup=manual, so the session only ever comes up when the driver
// stages the volume.
func (d *initiatorDriver) login(targetIqn string, portal string) error {
	if d.tools.hasSession(targetIqn, portal) {
		log.Infof("Session[%s] already exists.", targetIqn)
		return nil
	}

	if err := d.tools.iscsiadm_node_new(targetIqn, portal); err != nil {
		log.Errorf("Failed to create node record for target [%s] portal [%s]: %v", targetIqn, portal, err)
		return err
	}

	if err := d.tools.iscsiadm_login(targetIqn, portal); err != nil {
		log.Errorf("Failed in login of the target: %v", err)
		return err
	}

	if err := d.tools.iscsiadm_update_node_startup(targetIqn, portal); err != nil {
		log.Warnf("Failed to update target node.startup to manual: %v", err)
	}

	log.Infof("Login target portal [%s], iqn [%s].", portal, targetIqn)

	return nil
}

// iscsiadm_list_node_iqns returns the IQNs of every node record persisted in
// the local iscsi database ('iscsiadm -m node').
func (t *tools) iscsiadm_list_node_iqns() ([]string, error) {
	cmd := t.iscsiadm("-m", "node")
	out, err := cmd.CombinedOutput()
	if err != nil {
		// exit 21 means the node DB is empty — an empty list, not an error.
		if exitErr, ok := err.(utilexec.ExitError); ok && exitErr.ExitStatus() == 21 {
			return []string{}, nil
		}
		return nil, fmt.Errorf("%s (%v)", string(out), err)
	}

	var iqns []string
	seen := make(map[string]bool)
	for _, line := range strings.Split(string(out), "\n") {
		e := strings.Fields(line)
		if len(e) < 2 {
			continue
		}
		// iscsiadm -m node lists one entry per (target, portal) pair; the same
		// IQN appears once per portal. Keep one delete per IQN.
		if seen[e[1]] {
			continue
		}
		seen[e[1]] = true
		iqns = append(iqns, e[1])
	}
	return iqns, nil
}

// sweepStaleISCSINodeRecords deletes persisted node records for Synology
// CSI-managed targets that have no live session on this node. Records left by
// older driver versions (or by anything that slipped through teardown) come
// back as automatic logins on iscsid restarts and node boots; with
// max_sessions=1 per target those replays can lock other nodes out. Any
// volume staged later recreates its record on demand (see login), so removing
// an unowned record is always safe. Non-Synology IQNs are never touched.
func (d *initiatorDriver) sweepStaleISCSINodeRecords() {
	live := make(map[string]bool)
	for _, s := range d.tools.iscsiadm_session() {
		live[s.Iqn] = true
	}

	iqns, err := d.tools.iscsiadm_list_node_iqns()
	if err != nil {
		log.Warnf("iscsi sweep: failed to list node records: %v", err)
		return
	}

	for _, iqn := range iqns {
		if !strings.HasPrefix(iqn, models.IqnPrefix) || live[iqn] {
			continue
		}
		if err := d.tools.iscsiadm_node_delete_all(iqn); err != nil {
			log.Warnf("iscsi sweep: failed to remove stale node records for %s: %v", iqn, err)
		} else {
			log.Infof("iscsi sweep: removed stale node records for %s (no live session)", iqn)
		}
	}
}

func (d *initiatorDriver) logout(targetIqn string, ip string) error {
	if d.tools.hasSession(targetIqn, "") {
		portal := fmt.Sprintf("%s:%d", ip, ISCSIPort)
		if err := d.tools.iscsiadm_logout(targetIqn); err != nil {
			log.Errorf("Failed in logout of the target.\nTarget [%s], Portal [%s], Err[%v]",
				targetIqn, portal, err)
			return err
		}
		log.Infof("Logout target portal [%s], iqn [%s].", portal, targetIqn)
	} else {
		log.Infof("Session[%s] doesn't exist.", targetIqn)
	}

	if err := d.tools.iscsiadm_node_delete_all(targetIqn); err != nil {
		log.Warnf("Failed to remove iscsi node DB records for target %s: %v", targetIqn, err)
	}

	return nil
}

func (d *initiatorDriver) rescan(targetIqn string) error {
	if !d.tools.hasSession(targetIqn, "") {
		msg := fmt.Sprintf("Session[%s] doesn't exist.", targetIqn)
		log.Error(msg)
		return errors.New(msg)
	}

	if err := d.tools.iscsiadm_rescan(targetIqn); err != nil {
		log.Errorf("Failed in rescan of the target.\nTarget [%s], Err[%v]",
			targetIqn, err)
		return err
	}

	log.Infof("Rescan target iqn [%s].", targetIqn)

	return nil
}
