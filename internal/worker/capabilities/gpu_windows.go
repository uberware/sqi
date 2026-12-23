// SPDX-License-Identifier: AGPL-3.0-or-later

package capabilities

import (
	"fmt"
	"math"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// displayClass is GUID_DEVCLASS_DISPLAY, the setup class of display adapters.
var displayClass = windows.GUID{
	Data1: 0x4d36e968, Data2: 0xe325, Data3: 0x11ce,
	Data4: [8]byte{0xbf, 0xc1, 0x08, 0x00, 0x2b, 0xe1, 0x03, 0x18},
}

// displayAdapters lists the display adapters present on the host. It reads them
// from the device tree rather than DXGI or DXCore, which leave out compute-only
// cards and report less than a card's nominal memory.
func displayAdapters() ([]displayAdapter, error) {
	devices, err := windows.SetupDiGetClassDevsEx(&displayClass, "", 0, windows.DIGCF_PRESENT, 0, "")
	if err != nil {
		return nil, fmt.Errorf("list display devices: %w", err)
	}
	defer devices.Close()

	var adapters []displayAdapter
	for i := 0; ; i++ {
		dev, err := devices.EnumDeviceInfo(i)
		if err != nil {
			// ERROR_NO_MORE_ITEMS, or a list that cannot be read further: the
			// adapters read so far are the result either way.
			return adapters, nil
		}
		adapters = append(adapters, readDisplayAdapter(devices, dev))
	}
}

// readDisplayAdapter describes one device. A property that cannot be read is
// left at its zero value.
func readDisplayAdapter(devices windows.DevInfo, dev *windows.DevInfoData) displayAdapter {
	var a displayAdapter
	property := func(p windows.SPDRP) any {
		v, err := devices.DeviceRegistryProperty(dev, p)
		if err != nil {
			return nil
		}
		return v
	}
	if ids, ok := property(windows.SPDRP_HARDWAREID).([]string); ok && len(ids) > 0 {
		a.hardwareID = ids[0]
	}
	if s, ok := property(windows.SPDRP_DEVICEDESC).(string); ok {
		a.model = s
	}
	if s, ok := property(windows.SPDRP_SERVICE).(string); ok {
		a.service = s
	}
	if n, ok := property(windows.SPDRP_BUSNUMBER).(uint32); ok {
		a.bus = int(n)
	}
	var status, problem uint32
	if err := windows.CM_Get_DevNode_Status(&status, &problem, dev.DevInst, 0); err == nil {
		a.working = status&windows.DN_HAS_PROBLEM == 0
	}
	a.memory = driverMemory(devices, dev)
	return a
}

// driverMemory returns the memory size in bytes that the device's driver
// recorded in the registry, or 0.
func driverMemory(devices windows.DevInfo, dev *windows.DevInfoData) uint64 {
	h, err := devices.OpenDevRegKey(dev, windows.DICS_FLAG_GLOBAL, 0, windows.DIREG_DRV, windows.KEY_QUERY_VALUE)
	if err != nil {
		return 0
	}
	key := registry.Key(h)
	defer key.Close()

	// MemorySize is 32 bits wide and cannot describe a card with 4 GiB or more,
	// so it is only for a driver that does not write qwMemorySize.
	for _, name := range []string{"HardwareInformation.qwMemorySize", "HardwareInformation.MemorySize"} {
		buf := make([]byte, 8)
		if n, _, err := key.GetValue(name, buf); err == nil {
			if size := adapterMemory(buf[:n]); size > 0 {
				return size
			}
		}
	}
	return 0
}

// ── DXCore ────────────────────────────────────────────────────────────────────
//
// The vtables below list their methods up to the last one used, in the order of
// dxcore_interface.h.

type dxcoreFactory struct {
	vtbl *struct{ QueryInterface, AddRef, Release, CreateAdapterList uintptr }
}

type dxcoreAdapterList struct {
	vtbl *struct{ QueryInterface, AddRef, Release, GetAdapter, GetAdapterCount uintptr }
}

type dxcoreAdapter struct {
	vtbl *struct {
		QueryInterface, AddRef, Release                    uintptr
		IsValid, IsAttributeSupported, IsPropertySupported uintptr
		GetProperty                                        uintptr
	}
}

var (
	iidDXCoreFactory     = windows.GUID{Data1: 0x78ee5945, Data2: 0xc36e, Data3: 0x4b13, Data4: [8]byte{0xa6, 0x69, 0x00, 0x5d, 0xd1, 0x1c, 0x0f, 0x06}}
	iidDXCoreAdapterList = windows.GUID{Data1: 0x526c7776, Data2: 0x40e9, Data3: 0x459b, Data4: [8]byte{0xb7, 0x11, 0xf3, 0x2a, 0xd7, 0x6d, 0xfc, 0x28}}
	iidDXCoreAdapter     = windows.GUID{Data1: 0xf0db4c7f, Data2: 0xfe5a, Data3: 0x42a2, Data4: [8]byte{0xbd, 0x62, 0xf2, 0xa6, 0xcf, 0x6f, 0xc8, 0x3e}}

	dxcoreD3D11Graphics = windows.GUID{Data1: 0x8c47866b, Data2: 0x7583, Data3: 0x450d, Data4: [8]byte{0xf0, 0xf0, 0x6b, 0xad, 0xa8, 0x95, 0xaf, 0x4b}}

	procDXCoreCreateAdapterFactory = windows.NewLazySystemDLL("dxcore.dll").NewProc("DXCoreCreateAdapterFactory")
)

// DXCoreAdapterProperty values.
const (
	dxcoreHardwareID   = 3
	dxcoreIsIntegrated = 12
)

// integratedAdapters returns whether each adapter DXCore can answer for is
// integrated. It returns nil when DXCore is missing (Windows before build 18936)
// or fails.
func integratedAdapters() map[pciID]bool {
	if procDXCoreCreateAdapterFactory.Find() != nil {
		return nil
	}
	var factory *dxcoreFactory
	hr, _, _ := procDXCoreCreateAdapterFactory.Call( //nolint:errcheck // success is the HRESULT in r1
		uintptr(unsafe.Pointer(&iidDXCoreFactory)), uintptr(unsafe.Pointer(&factory)),
	)
	if hr != 0 || factory == nil {
		return nil
	}
	defer syscall.SyscallN(factory.vtbl.Release, uintptr(unsafe.Pointer(factory))) //nolint:errcheck // returns a reference count

	var list *dxcoreAdapterList
	hr, _, _ = syscall.SyscallN( //nolint:errcheck // success is the HRESULT in r1
		factory.vtbl.CreateAdapterList, uintptr(unsafe.Pointer(factory)),
		1, uintptr(unsafe.Pointer(&dxcoreD3D11Graphics)),
		uintptr(unsafe.Pointer(&iidDXCoreAdapterList)), uintptr(unsafe.Pointer(&list)),
	)
	if hr != 0 || list == nil {
		return nil
	}
	defer syscall.SyscallN(list.vtbl.Release, uintptr(unsafe.Pointer(list))) //nolint:errcheck // returns a reference count

	integrated := map[pciID]bool{}
	count, _, _ := syscall.SyscallN(list.vtbl.GetAdapterCount, uintptr(unsafe.Pointer(list))) //nolint:errcheck // cannot fail
	// The count is a uint32; the upper half of the register is undefined.
	for i := range count & math.MaxUint32 {
		var adapter *dxcoreAdapter
		hr, _, _ = syscall.SyscallN( //nolint:errcheck // success is the HRESULT in r1
			list.vtbl.GetAdapter, uintptr(unsafe.Pointer(list)), i,
			uintptr(unsafe.Pointer(&iidDXCoreAdapter)), uintptr(unsafe.Pointer(&adapter)),
		)
		if hr != 0 || adapter == nil {
			continue
		}
		var id struct{ vendor, device, subsystem, revision uint32 }
		var isIntegrated bool
		if adapter.property(dxcoreHardwareID, unsafe.Pointer(&id), unsafe.Sizeof(id)) &&
			adapter.property(dxcoreIsIntegrated, unsafe.Pointer(&isIntegrated), unsafe.Sizeof(isIntegrated)) {
			integrated[pciID{vendor: id.vendor, device: id.device}] = isIntegrated
		}
		syscall.SyscallN(adapter.vtbl.Release, uintptr(unsafe.Pointer(adapter))) //nolint:errcheck // returns a reference count
	}
	return integrated
}

// property reads a DXCoreAdapterProperty of size bytes into dst and reports
// whether it could.
func (a *dxcoreAdapter) property(property uintptr, dst unsafe.Pointer, size uintptr) bool {
	hr, _, _ := syscall.SyscallN( //nolint:errcheck // success is the HRESULT in r1
		a.vtbl.GetProperty, uintptr(unsafe.Pointer(a)), property, size, uintptr(dst),
	)
	return hr == 0
}
