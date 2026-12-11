// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build !go1.27

package expr

import _ "embed"

// nameAliases is Unicode 15.0.0's NameAliases.txt, matching the runenames
// tables golang.org/x/text builds before go1.27.
//
//go:embed NameAliases-15.0.0.txt
var nameAliases string
