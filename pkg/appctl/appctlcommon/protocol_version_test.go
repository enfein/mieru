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
	"strings"
	"testing"

	pb "github.com/enfein/mieru/v3/pkg/appctl/appctlpb"
	"github.com/enfein/mieru/v3/pkg/version"
)

func TestDefaultProtocolVersion(t *testing.T) {
	v, err := version.Parse(version.AppVersion)
	if err != nil {
		t.Fatalf("version.Parse(%q) failed: %v", version.AppVersion, err)
	}
	got := DefaultProtocolVersion()
	want := pb.ProtocolVersion(v.Major)
	if got != want {
		t.Fatalf("DefaultProtocolVersion() = %v, want %v", got, want)
	}
	if !IsValidProtocolVersion(got) {
		t.Fatalf("DefaultProtocolVersion() = %v is not valid", got)
	}
}

func TestDefaultProtocolVersionFromAppVersion(t *testing.T) {
	cases := []struct {
		appVersion string
		want       pb.ProtocolVersion
		wantPanic  bool
	}{
		{"3.41.0", pb.ProtocolVersion_PROTOCOL_VERSION_3, false},
		{"4.0.0", pb.ProtocolVersion_PROTOCOL_VERSION_4, false},
		{"4.2.1-beta.1", pb.ProtocolVersion_PROTOCOL_VERSION_4, false},
		{"0.1.0", pb.ProtocolVersion_PROTOCOL_VERSION_0, true},
		{"2.0.0", pb.ProtocolVersion_PROTOCOL_VERSION_0, true},
		{"99.0.0", pb.ProtocolVersion_PROTOCOL_VERSION_0, true},
		{"invalid", pb.ProtocolVersion_PROTOCOL_VERSION_0, true},
	}

	for _, c := range cases {
		t.Run(c.appVersion, func(t *testing.T) {
			defer func() {
				r := recover()
				if (r != nil) != c.wantPanic {
					t.Fatalf("panic = %v, wantPanic = %v", r, c.wantPanic)
				}
			}()
			got := defaultProtocolVersionFromAppVersion(c.appVersion)
			if got != c.want {
				t.Fatalf("defaultProtocolVersionFromAppVersion(%q) = %v, want %v", c.appVersion, got, c.want)
			}
		})
	}
}

func TestValidateProtocolVersion(t *testing.T) {
	unknown2 := pb.ProtocolVersion(2)
	unknownNeg := pb.ProtocolVersion(-1)
	unknown99 := pb.ProtocolVersion(99)

	cases := []struct {
		name    string
		version *pb.ProtocolVersion
		wantErr string
	}{
		{"nil", nil, ""},
		{"v3", pb.ProtocolVersion_PROTOCOL_VERSION_3.Enum(), ""},
		{"v4", pb.ProtocolVersion_PROTOCOL_VERSION_4.Enum(), ""},
		{"v0", pb.ProtocolVersion_PROTOCOL_VERSION_0.Enum(), "protocol version PROTOCOL_VERSION_0 is invalid"},
		{"unknown_2", &unknown2, "protocol version 2 is invalid"},
		{"unknown_neg", &unknownNeg, "protocol version -1 is invalid"},
		{"unknown_99", &unknown99, "protocol version 99 is invalid"},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := ValidateProtocolVersion(c.version)
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("ValidateProtocolVersion(%v) error = %v, want %q", c.version, err, c.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ValidateProtocolVersion(%v) unexpected error: %v", c.version, err)
			}
		})
	}
}
