//go:build unix

package runtimebundle

import "syscall"

const nonblock = syscall.O_NONBLOCK
