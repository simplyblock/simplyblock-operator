// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The host's loop devices, through atlas-lib/loopdev, behind the Loops
// interface the driver is tested against.

package controlplanestorage

import "github.com/simplyblock/atlas/loopdev"

// HostLoops adapts a loopdev.Manager to Loops.
func HostLoops(m *loopdev.Manager) Loops { return hostLoops{m: m} }

type hostLoops struct{ m *loopdev.Manager }

func (h hostLoops) Probe() error { return h.m.Probe() }

func (h hostLoops) Find(backing string) (string, bool, error) { return h.m.Find(backing) }

func (h hostLoops) Attach(backing string) (string, func() error, error) {
	dev, err := h.m.Attach(backing)
	if err != nil {
		return "", nil, err
	}
	return dev.Path, dev.Close, nil
}
