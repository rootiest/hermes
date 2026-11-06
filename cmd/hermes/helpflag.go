// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

// isHelp is true for an argument that asks for help: a command given it prints its usage and does nothing else.
func isHelp(a string) bool { return a == "-h" || a == "--help" || a == "help" }
