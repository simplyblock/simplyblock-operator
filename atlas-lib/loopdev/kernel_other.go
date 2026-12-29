// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Loop devices exist only on Linux. Elsewhere the package builds, so its
// consumers do, and every call reports that the node has no loop devices.

//go:build !linux

package loopdev

import "errors"

// hostKernel has no loop devices to offer off Linux.
type hostKernel struct{}

var errUnsupported = errors.New("loop devices exist only on Linux")

func (hostKernel) FreeIndex(string) (int, error) { return 0, errUnsupported }

func (hostKernel) Open(string) (Handle, error) { return nil, errUnsupported }

func (hostKernel) Stat(string) (FileID, error) { return FileID{}, errUnsupported }

func (hostKernel) Backing(string) (FileID, error) { return FileID{}, errUnsupported }
