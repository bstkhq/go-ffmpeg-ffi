//go:build !windows && (amd64 || arm64)

package bindings

func nativeSWResampleVersion(handle uintptr) (func() uint32, error) {
	version, err := registerVersionFunction(handle, "swresample_version")
	if err != nil {
		return nil, nil // A minimal core need not import swresample.
	}
	return version, nil
}
