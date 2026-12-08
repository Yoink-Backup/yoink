package storetest

// VersityGW is versitygw's POSIX gateway (github.com/versity/versitygw, Apache-2.0, v1.11.0) by the digest of its
// release, the S3 object store the core's tests run against; it belongs to the tests alone, so they never read a recipe.
const VersityGW = "ghcr.io/versity/versitygw@sha256:5da5e2cd887eec7ae6ab1cd6f5099207c754964358ab6351da2a9d6b80507e4e"

// VersityGWEmulator is the gateway with a POSIX backend in a fresh directory, serving region on port 7070 with the
// root key accessKey and secretKey; its health endpoint is /health.
func VersityGWEmulator(region, accessKey, secretKey string) Emulator {
	return Emulator{Image: VersityGW, Port: "7070", Tmpfs: []string{"/data"}, Env: map[string]string{
		"VGW_BACKEND": "posix", "VGW_BACKEND_ARG": "/data", "VGW_PORT": ":7070", "VGW_REGION": region, "VGW_HEALTH": "/health",
		"ROOT_ACCESS_KEY": accessKey, "ROOT_SECRET_KEY": secretKey,
	}}
}
