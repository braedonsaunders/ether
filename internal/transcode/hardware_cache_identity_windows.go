package transcode

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// Enumerate present display adapters through SetupAPI. WMI and FFmpeg are
// deliberately avoided here so validating a saved result launches no tools.
func hardwareHostIdentity() ([]string, error) {
	display, err := windows.GUIDFromString("{4d36e968-e325-11ce-bfc1-08002be10318}")
	if err != nil {
		return nil, err
	}
	devices, err := windows.SetupDiGetClassDevsEx(&display, "", 0, windows.DIGCF_PRESENT, 0, "")
	if err != nil {
		return nil, err
	}
	defer devices.Close()
	var ids []string
	for i := 0; ; i++ {
		dev, err := windows.SetupDiEnumDeviceInfo(devices, i)
		if errors.Is(err, windows.ERROR_NO_MORE_ITEMS) {
			break
		}
		if err != nil {
			return nil, err
		}
		id, err := windows.SetupDiGetDeviceInstanceId(devices, dev)
		if err != nil {
			return nil, err
		}
		value, err := windows.SetupDiGetDeviceRegistryProperty(devices, dev, windows.SPDRP_DRIVER)
		if errors.Is(err, windows.ERROR_INVALID_DATA) {
			ids = append(ids, id+":no-driver")
			continue
		}
		if err != nil {
			return nil, err
		}
		driver, ok := value.(string)
		if !ok || driver == "" {
			return nil, fmt.Errorf("missing display driver key for %s", id)
		}
		key, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Control\Class\`+driver, registry.QUERY_VALUE)
		if err != nil {
			return nil, err
		}
		version, _, versionErr := key.GetStringValue("DriverVersion")
		date, _, _ := key.GetStringValue("DriverDate")
		inf, _, _ := key.GetStringValue("InfPath")
		_ = key.Close()
		if versionErr != nil {
			return nil, versionErr
		}
		ids = append(ids, strings.Join([]string{id, driver, version, date, inf}, ":"))
	}
	slices.Sort(ids)
	os := windows.RtlGetVersion()
	return append([]string{fmt.Sprintf("windows:%d.%d.%d", os.MajorVersion, os.MinorVersion, os.BuildNumber)}, ids...), nil
}
