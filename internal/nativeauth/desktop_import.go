package nativeauth

import "reflect"

// CheckStoredDesktopImport compares a sealed predecessor under the revision
// lock. An obsolete document may veto a relabel but can never become a client.
func CheckStoredDesktopImport(previous []byte, next Deployment, preserve bool) (bool, error) {
	prior, err := decodeDeployment(previous, false)
	if err != nil {
		// A superseded mobile document has no desktop baseline.
		if err.Error() == "native_desktop_required" {
			return CheckDesktopImport(nil, next, preserve)
		}
		return false, err
	}
	prior, err = normalizeDeployment(prior)
	if err != nil {
		return false, err
	}
	return CheckDesktopImport(&prior, next, preserve)
}

func CheckDesktopImport(current *Deployment, next Deployment, preserve bool) (bool, error) {
	if next.ProtocolVersion != DesktopImportVersion {
		return false, rejection("native_desktop_import_version")
	}
	if current != nil && preserve && reflect.DeepEqual(*current, next) {
		return true, nil
	}
	if current != nil && current.ProtocolVersion != next.ProtocolVersion {
		prior := *current
		prior.ProtocolVersion = next.ProtocolVersion
		if reflect.DeepEqual(prior, next) {
			return false, rejection("native_desktop_version_only")
		}
	}
	return false, nil
}
