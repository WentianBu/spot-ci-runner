// Package guest provides the readiness check for legacy trusted images.
package guest

import _ "embed"

// Control is the same script installed by install.sh on new images.
//
//go:embed control
var Control string
