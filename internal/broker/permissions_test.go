package broker

import "github.com/Yoink-Backup/yoink/internal/permissions/recorded"

// sealAPI records the requests of the broker's seal and fetch adapters.
var sealAPI = recorded.For("", "backup-broker")
