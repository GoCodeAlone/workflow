//go:build !unix

package signing

import "os"

// Windows regular filesystem opens have no Unix FIFO mode. The root and
// same-file checks still reject nonregular or re-targeted filesystem entries.
const regularReadFlags = os.O_RDONLY
