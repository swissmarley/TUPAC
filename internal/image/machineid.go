package image

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
)

// MachineIDFile holds a VZMacMachineIdentifier.dataRepresentation, in an image directory
// (sealed images) and in each macOS sandbox directory.
const MachineIDFile = "machine-id.bin"

// MacOSMachineID returns the machine identifier a macOS image's auxiliary storage (NVRAM
// and boot policy) belongs to: the image's machine-id.bin, or else the "ecid" of its Tart
// config. Every VM cloned from the image must boot with it, as Tart's clones do: a VM
// started with a different identifier on the same auxiliary storage does not come up
// reliably.
func MacOSMachineID(dir string) ([]byte, bool) {
	if b, err := os.ReadFile(filepath.Join(dir, MachineIDFile)); err == nil && len(b) > 0 {
		return b, true
	}
	raw, err := os.ReadFile(filepath.Join(dir, "tart-config.json"))
	if err != nil {
		return nil, false
	}
	var tc TartConfig
	if json.Unmarshal(raw, &tc) != nil || tc.ECID == "" {
		return nil, false
	}
	b, err := base64.StdEncoding.DecodeString(tc.ECID)
	if err != nil || len(b) == 0 {
		return nil, false
	}
	return b, true
}
