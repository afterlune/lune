package platform

import (
	"bytes"
	"golang.org/x/sys/windows"
	"unsafe"
)

func dpapi(src []byte, seal bool) ([]byte, error) {
	if len(src) == 0 {
		return nil, ErrVault
	}
	input := windows.DataBlob{Size: uint32(len(src)), Data: &src[0]}
	var out windows.DataBlob
	var err error
	if seal {
		err = windows.CryptProtectData(&input, nil, nil, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out)
	} else {
		err = windows.CryptUnprotectData(&input, nil, nil, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out)
	}
	if err != nil || out.Data == nil {
		return nil, ErrVault
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(out.Data)))
	return bytes.Clone(unsafe.Slice(out.Data, out.Size)), nil
}
func wrapPrivateKey(key []byte) ([]byte, error)   { return dpapi(key, true) }
func unwrapPrivateKey(env []byte) ([]byte, error) { return dpapi(env, false) }
