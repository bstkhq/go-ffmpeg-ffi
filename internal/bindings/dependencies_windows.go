//go:build windows && (amd64 || arm64)

package bindings

import (
	"debug/pe"
	"encoding/binary"
	"fmt"
	"strings"
	"syscall"
	"unsafe"
)

var (
	kernel32          = syscall.NewLazyDLL("kernel32.dll")
	getModuleFileName = kernel32.NewProc("GetModuleFileNameW")
	readProcessMemory = kernel32.NewProc("ReadProcessMemory")
	getModuleHandleEx = kernel32.NewProc("GetModuleHandleExW")
)

// nativeSWResampleVersion follows an actual import address, never PATH or a
// separately loaded DLL. Minimal codec builds with no such import are valid.
func nativeSWResampleVersion(handle uintptr) (func() uint32, error) {
	path := make([]uint16, 32768)
	n, _, callErr := getModuleFileName.Call(handle, uintptr(unsafe.Pointer(&path[0])), uintptr(len(path)))
	if n == 0 || n >= uintptr(len(path)) {
		return nil, fmt.Errorf("GetModuleFileNameW: %v", callErr)
	}
	file, err := pe.Open(syscall.UTF16ToString(path[:n]))
	if err != nil {
		return nil, err
	}
	defer file.Close()
	thunk, err := swresampleImportThunk(file)
	if err != nil || thunk == 0 {
		return nil, err
	}
	var address, bytesRead uintptr
	ok, _, callErr := readProcessMemory.Call(^uintptr(0), handle+uintptr(thunk),
		uintptr(unsafe.Pointer(&address)), unsafe.Sizeof(address), uintptr(unsafe.Pointer(&bytesRead)))
	if ok == 0 || bytesRead != unsafe.Sizeof(address) || address == 0 {
		return nil, fmt.Errorf("ReadProcessMemory(import address): %v", callErr)
	}
	var dependency syscall.Handle
	// FROM_ADDRESS resolves the module containing the function that the core
	// actually imports. The extra reference is released after reading its version.
	ok, _, callErr = getModuleHandleEx.Call(4, address, uintptr(unsafe.Pointer(&dependency)))
	if ok == 0 {
		return nil, fmt.Errorf("GetModuleHandleExW(import address): %v", callErr)
	}
	defer syscall.FreeLibrary(dependency)
	version, err := registerVersionFunction(uintptr(dependency), "swresample_version")
	if err != nil {
		return nil, err
	}
	value := version()
	return func() uint32 { return value }, nil
}

// swresampleImportThunk returns the RVA of the first resolved import pointer.
// Both supported Windows architectures use PE32+ and 64-bit import pointers.
func swresampleImportThunk(file *pe.File) (uint32, error) {
	header, ok := file.OptionalHeader.(*pe.OptionalHeader64)
	if !ok {
		return 0, fmt.Errorf("expected a PE32+ core library")
	}
	if header.NumberOfRvaAndSizes <= pe.IMAGE_DIRECTORY_ENTRY_IMPORT {
		return 0, nil
	}
	directory := header.DataDirectory[pe.IMAGE_DIRECTORY_ENTRY_IMPORT]
	if directory.VirtualAddress == 0 || directory.Size == 0 {
		return 0, nil
	}
	readRVA := func(rva uint32) ([]byte, error) {
		for _, section := range file.Sections {
			if rva >= section.VirtualAddress && uint64(rva)-uint64(section.VirtualAddress) < uint64(section.Size) {
				data, err := section.Data()
				if err != nil {
					return nil, err
				}
				return data[rva-section.VirtualAddress:], nil
			}
		}
		return nil, fmt.Errorf("unmapped PE RVA %#x", rva)
	}
	data, err := readRVA(directory.VirtualAddress)
	if err != nil {
		return 0, err
	}
	if uint64(directory.Size) > uint64(len(data)) {
		return 0, fmt.Errorf("truncated PE import directory")
	}
	for data = data[:directory.Size]; len(data) >= 20; data = data[20:] {
		nameRVA := binary.LittleEndian.Uint32(data[12:16])
		thunk := binary.LittleEndian.Uint32(data[16:20])
		if nameRVA == 0 && thunk == 0 {
			return 0, nil
		}
		name, err := readRVA(nameRVA)
		if err != nil {
			return 0, err
		}
		end := strings.IndexByte(string(name), 0)
		if end < 0 {
			return 0, fmt.Errorf("unterminated PE import name")
		}
		if strings.EqualFold(string(name[:end]), "swresample-4.dll") || strings.EqualFold(string(name[:end]), "swresample.dll") {
			if thunk == 0 || uint64(thunk)+8 > uint64(header.SizeOfImage) {
				return 0, fmt.Errorf("invalid swresample import address")
			}
			return thunk, nil
		}
	}
	return 0, fmt.Errorf("unterminated PE import directory")
}
