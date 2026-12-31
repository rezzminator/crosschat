// Package crosschat holds the omp extension this binary hands to each omp it
// starts, so that nothing of crosschat is installed in the person's omp home.
package crosschat

import "embed"

// OMPExtension is plugins/crosschat's omp.js and the files it reads beside it.
//
//go:embed plugins/crosschat/omp.js plugins/crosschat/log.js plugins/crosschat/tools.js plugins/crosschat/package.json
var OMPExtension embed.FS

// OMPExtensionDir is the folder of OMPExtension that holds omp.js.
const OMPExtensionDir = "plugins/crosschat"
