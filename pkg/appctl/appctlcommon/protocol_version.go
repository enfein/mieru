// Copyright (C) 2026  mieru authors
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU General Public License for more details.
//
// You should have received a copy of the GNU General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package appctlcommon

import (
	"fmt"
	"os"

	pb "github.com/enfein/mieru/v3/pkg/appctl/appctlpb"
	"github.com/enfein/mieru/v3/pkg/version"
)

const EnvTestOnlyProtocolVersion4 = "TESTONLY_ENABLE_MIERU_PROTOCOL_VERSION_4"

// DefaultProtocolVersion returns the default protocol version derived from
// the major version of version.AppVersion.
func DefaultProtocolVersion() pb.ProtocolVersion {
	if _, found := os.LookupEnv(EnvTestOnlyProtocolVersion4); found {
		return pb.ProtocolVersion_PROTOCOL_VERSION_4
	}
	return defaultProtocolVersionFromAppVersion(version.AppVersion)
}

func defaultProtocolVersionFromAppVersion(appVersion string) pb.ProtocolVersion {
	v, err := version.Parse(appVersion)
	if err != nil {
		panic(fmt.Sprintf("failed to parse AppVersion %q: %v", appVersion, err))
	}
	pv := pb.ProtocolVersion(v.Major)
	if !IsValidProtocolVersion(pv) {
		panic(fmt.Sprintf("unsupported protocol version %d derived from AppVersion %q", v.Major, appVersion))
	}
	return pv
}

// IsValidProtocolVersion returns true if v is a supported protocol version.
func IsValidProtocolVersion(v pb.ProtocolVersion) bool {
	if v == pb.ProtocolVersion_PROTOCOL_VERSION_0 {
		return false
	}
	_, ok := pb.ProtocolVersion_name[int32(v)]
	return ok
}

// ValidateProtocolVersion validates an optional protocol version.
// A nil value means the protocol version is not provided and is valid.
func ValidateProtocolVersion(v *pb.ProtocolVersion) error {
	if v == nil {
		return nil
	}
	if !IsValidProtocolVersion(*v) {
		return fmt.Errorf("protocol version %s is invalid", v.String())
	}
	return nil
}
