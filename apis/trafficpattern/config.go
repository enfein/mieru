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

package trafficpattern

import (
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"math"

	"github.com/enfein/mieru/v3/pkg/appctl/appctlpb"
	"github.com/enfein/mieru/v3/pkg/rng"
	"google.golang.org/protobuf/proto"
)

const (
	maxPaddingLen           = 255
	maxNoncePatternLen      = 12
	maxTCPFragmentSleepMs   = 100
	maxTCPFragmentLen       = 1024
	implicitMaxTCPFragLen   = 64
	maxTCPFragments         = 16
	implicitMaxTCPFragments = 8
)

// Config stores the traffic pattern configuration.
type Config struct {
	original  *appctlpb.TrafficPattern
	effective *appctlpb.TrafficPattern
}

// NewConfig creates a new traffic pattern configuration from a protobuf message.
// It returns an error if the protobuf message is invalid.
func NewConfig(original *appctlpb.TrafficPattern) (*Config, error) {
	if original == nil {
		// Use an empty traffic pattern.
		original = &appctlpb.TrafficPattern{}
	}
	if err := Validate(original); err != nil {
		return nil, fmt.Errorf("TrafficPattern is invalid: %w", err)
	}
	c := &Config{
		original:  original,
		effective: proto.Clone(original).(*appctlpb.TrafficPattern),
	}
	c.generateImplicitTrafficPattern()
	return c, nil
}

// Original returns the original traffic pattern.
func (c *Config) Original() *appctlpb.TrafficPattern {
	return c.original
}

// Effective returns the effective traffic pattern.
func (c *Config) Effective() *appctlpb.TrafficPattern {
	return c.effective
}

// Encode returns a base64 encoded string of the traffic pattern
// from the protobuf message.
func Encode(pattern *appctlpb.TrafficPattern) string {
	b, err := proto.Marshal(pattern)
	if err != nil {
		return ""
	}
	return base64.StdEncoding.EncodeToString(b)
}

// Decode decodes the base64 encoded string of the traffic pattern
// into the protobuf message.
func Decode(encoded string) (*appctlpb.TrafficPattern, error) {
	b, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("decode base64 string failed: %w", err)
	}
	pattern := &appctlpb.TrafficPattern{}
	if err := proto.Unmarshal(b, pattern); err != nil {
		return nil, fmt.Errorf("proto.Unmarshal() failed: %w", err)
	}
	return pattern, nil
}

// Validate validates the traffic pattern protobuf message.
func Validate(pattern *appctlpb.TrafficPattern) error {
	if pattern == nil {
		return nil
	}
	if err := validateTCPFragment(pattern.GetTcpFragment()); err != nil {
		return err
	}
	if err := validateNoncePattern(pattern.GetNonce()); err != nil {
		return err
	}
	if err := validatePaddingPattern(pattern.GetPadding()); err != nil {
		return err
	}
	if err := validateLowEntropyPattern(pattern.GetLowEntropy()); err != nil {
		return err
	}
	return nil
}

func (c *Config) generateImplicitTrafficPattern() {
	seed := int(c.original.GetSeed())
	if c.original.Seed == nil {
		seed = rng.FixedIntVH(math.MaxInt32)
	}
	unlockAll := c.original.GetUnlockAll()
	c.generateTCPFragment(seed, unlockAll)
	c.generateNoncePattern(seed, unlockAll)
	c.generatePaddingPattern(seed, unlockAll)
	c.generateLowEntropyPattern(seed, unlockAll)
}

func (c *Config) generateTCPFragment(seed int, unlockAll bool) {
	if c.effective.TcpFragment == nil {
		c.effective.TcpFragment = &appctlpb.TCPFragment{}
	}
	f := c.effective.TcpFragment

	if c.original.TcpFragment == nil || c.original.TcpFragment.Enable == nil {
		if unlockAll {
			f.Enable = proto.Bool(rng.FixedInt(2, fmt.Sprintf("%d:tcpFragment.enable", seed)) == 1)
		} else {
			f.Enable = proto.Bool(false)
		}
	}

	if c.original.TcpFragment == nil || c.original.TcpFragment.MaxSleepMs == nil {
		if unlockAll {
			// Generate a random number in [1, maxTCPFragmentSleepMs]
			f.MaxSleepMs = proto.Int32(int32(rng.FixedInt(maxTCPFragmentSleepMs, fmt.Sprintf("%d:tcpFragment.maxSleepMs", seed))) + 1)
		} else {
			f.MaxSleepMs = proto.Int32(0)
		}
	}

	if c.original.TcpFragment == nil || c.original.TcpFragment.Target == nil {
		f.Target = appctlpb.TCPFragmentTarget_TCP_FRAGMENT_TARGET_FIRST_WRITE.Enum()
	}

	if c.original.TcpFragment == nil || c.original.TcpFragment.MinLen == nil {
		if unlockAll {
			upper := implicitMaxTCPFragLen
			if c.original.TcpFragment != nil && c.original.TcpFragment.MaxLen != nil && c.original.TcpFragment.GetMaxLen() > 0 {
				if int(c.original.TcpFragment.GetMaxLen()) < upper {
					upper = int(c.original.TcpFragment.GetMaxLen())
				}
			}
			f.MinLen = proto.Int32(int32(rng.FixedInt(upper+1, fmt.Sprintf("%d:tcpFragment.minLen", seed))))
		} else {
			f.MinLen = proto.Int32(0)
		}
	}

	if c.original.TcpFragment == nil || c.original.TcpFragment.MaxLen == nil {
		if unlockAll {
			minLen := int(f.GetMinLen())
			upper := implicitMaxTCPFragLen
			if minLen*2 > upper {
				upper = minLen * 2
			}
			if upper > maxTCPFragmentLen {
				upper = maxTCPFragmentLen
			}
			f.MaxLen = proto.Int32(int32(minLen + rng.FixedInt(upper-minLen+1, fmt.Sprintf("%d:tcpFragment.maxLen", seed))))
		} else {
			f.MaxLen = proto.Int32(0)
		}
	}

	if c.original.TcpFragment == nil || c.original.TcpFragment.MaxFragments == nil {
		if unlockAll {
			// Generate 0 or a value in [2, implicitMaxTCPFragments].
			v := rng.FixedInt(implicitMaxTCPFragments, fmt.Sprintf("%d:tcpFragment.maxFragments", seed))
			if v >= 1 {
				v++
			}
			f.MaxFragments = proto.Int32(int32(v))
		} else {
			f.MaxFragments = proto.Int32(0)
		}
	}
}

func (c *Config) generateNoncePattern(seed int, unlockAll bool) {
	if c.effective.Nonce == nil {
		c.effective.Nonce = &appctlpb.NoncePattern{}
	}
	n := c.effective.Nonce

	if c.original.Nonce == nil || c.original.Nonce.Type == nil {
		// Never generate NONCE_TYPE_FIXED (3) since it requires customHexStrings.
		if unlockAll {
			// Generate a random number in [0, 2]
			typeRange := 3
			n.Type = appctlpb.NonceType(rng.FixedInt(typeRange, fmt.Sprintf("%d:nonce.type", seed))).Enum()
		} else {
			// Generate a random number in [1, 2]
			typeRange := 2
			n.Type = appctlpb.NonceType(rng.FixedInt(typeRange, fmt.Sprintf("%d:nonce.type", seed)) + 1).Enum()
		}
	}

	if c.original.Nonce == nil || c.original.Nonce.ApplyToAllUDPPacket == nil {
		n.ApplyToAllUDPPacket = proto.Bool(rng.FixedInt(2, fmt.Sprintf("%d:nonce.applyToAllUDPPacket", seed)) == 1)
	}

	if c.original.Nonce == nil || c.original.Nonce.MinLen == nil {
		if unlockAll {
			// Generate a random number in [0, maxNoncePatternLen]
			minRange := maxNoncePatternLen + 1
			n.MinLen = proto.Int32(int32(rng.FixedInt(minRange, fmt.Sprintf("%d:nonce.minLen", seed))))
		} else {
			// Generate a random number in [6, maxNoncePatternLen]
			minRange := maxNoncePatternLen + 1 - 6
			n.MinLen = proto.Int32(int32(rng.FixedInt(minRange, fmt.Sprintf("%d:nonce.minLen", seed))) + 6)
		}
	}

	if c.original.Nonce == nil || c.original.Nonce.MaxLen == nil {
		minLen := int(n.GetMinLen())
		n.MaxLen = proto.Int32(int32(minLen + rng.FixedInt(maxNoncePatternLen+1-minLen, fmt.Sprintf("%d:nonce.maxLen", seed))))
	}
}

func (c *Config) generatePaddingPattern(seed int, unlockAll bool) {
	if c.effective.Padding == nil {
		c.effective.Padding = &appctlpb.PaddingPattern{}
	}
	p := c.effective.Padding

	if c.original.Padding == nil || c.original.Padding.MaxMiddlePaddingLen == nil {
		maxMiddlePaddingLen := rng.FixedInt(maxPaddingLen+1, fmt.Sprintf("%d:padding.maxMiddlePaddingLen", seed)) - 128
		if maxMiddlePaddingLen <= 0 {
			maxMiddlePaddingLen = 0
		}
		p.MaxMiddlePaddingLen = proto.Int32(int32(maxMiddlePaddingLen))
	}

	if c.original.Padding == nil || c.original.Padding.MaxEndPaddingLen == nil {
		if unlockAll {
			p.MaxEndPaddingLen = proto.Int32(int32(rng.FixedInt(maxPaddingLen+1, fmt.Sprintf("%d:padding.maxEndPaddingLen", seed))))
		} else {
			p.MaxEndPaddingLen = proto.Int32(maxPaddingLen)
		}
	}
}

func (c *Config) generateLowEntropyPattern(seed int, unlockAll bool) {
	if c.effective.LowEntropy == nil {
		c.effective.LowEntropy = &appctlpb.LowEntropyPattern{}
	}
	lowEntropy := c.effective.LowEntropy

	if c.original.LowEntropy == nil || c.original.LowEntropy.Mode == nil {
		if unlockAll {
			// Select uniformly from {OFF(0), 32(1), 40(2), 48(3), ASCII(5)}.
			// Never generate deprecated LOW_ENTROPY_MODE_56 (4).
			modes := [...]appctlpb.LowEntropyMode{
				appctlpb.LowEntropyMode_LOW_ENTROPY_MODE_OFF,
				appctlpb.LowEntropyMode_LOW_ENTROPY_MODE_32,
				appctlpb.LowEntropyMode_LOW_ENTROPY_MODE_40,
				appctlpb.LowEntropyMode_LOW_ENTROPY_MODE_48,
				appctlpb.LowEntropyMode_LOW_ENTROPY_MODE_ASCII,
			}
			idx := rng.FixedInt(len(modes), fmt.Sprintf("%d:lowEntropy.mode", seed))
			lowEntropy.Mode = modes[idx].Enum()
		} else {
			lowEntropy.Mode = appctlpb.LowEntropyMode_LOW_ENTROPY_MODE_OFF.Enum()
		}
	} else if lowEntropy.GetMode() == appctlpb.LowEntropyMode_LOW_ENTROPY_MODE_56 {
		lowEntropy.Mode = appctlpb.LowEntropyMode_LOW_ENTROPY_MODE_48.Enum()
	}

	if c.original.LowEntropy == nil || c.original.LowEntropy.MaskRotation == nil {
		rotationIndex := rng.FixedInt(len(appctlpb.LowEntropyMaskRotation_name), fmt.Sprintf("%d:lowEntropy.maskRotation", seed))
		var rotation appctlpb.LowEntropyMaskRotation
		if rotationIndex <= 15 {
			// No rotation or rotate right.
			rotation = appctlpb.LowEntropyMaskRotation(rotationIndex)
		} else {
			// Rotate left.
			rotation = appctlpb.LowEntropyMaskRotation((rotationIndex - 15) * 16)
		}
		lowEntropy.MaskRotation = rotation.Enum()
	}
}

func validateTCPFragment(fragment *appctlpb.TCPFragment) error {
	if fragment == nil {
		return nil
	}
	if fragment.MaxSleepMs != nil {
		if fragment.GetMaxSleepMs() < 0 {
			return fmt.Errorf("TCPFragment maxSleepMs %d is negative", fragment.GetMaxSleepMs())
		}
		if fragment.GetMaxSleepMs() > maxTCPFragmentSleepMs {
			return fmt.Errorf("TCPFragment maxSleepMs %d exceeds maximum value %d", fragment.GetMaxSleepMs(), maxTCPFragmentSleepMs)
		}
	}
	if fragment.Target != nil {
		if _, ok := appctlpb.TCPFragmentTarget_name[int32(fragment.GetTarget())]; !ok {
			return fmt.Errorf("TCPFragment target %d is invalid", fragment.GetTarget())
		}
	}
	if fragment.MinLen != nil {
		if fragment.GetMinLen() < 0 {
			return fmt.Errorf("TCPFragment minLen %d is negative", fragment.GetMinLen())
		}
		if fragment.GetMinLen() > maxTCPFragmentLen {
			return fmt.Errorf("TCPFragment minLen %d exceeds maximum value %d", fragment.GetMinLen(), maxTCPFragmentLen)
		}
	}
	if fragment.MaxLen != nil {
		if fragment.GetMaxLen() < 0 {
			return fmt.Errorf("TCPFragment maxLen %d is negative", fragment.GetMaxLen())
		}
		if fragment.GetMaxLen() > maxTCPFragmentLen {
			return fmt.Errorf("TCPFragment maxLen %d exceeds maximum value %d", fragment.GetMaxLen(), maxTCPFragmentLen)
		}
	}
	if fragment.GetMinLen() > 0 && fragment.GetMaxLen() > 0 && fragment.GetMinLen() > fragment.GetMaxLen() {
		return fmt.Errorf("TCPFragment minLen %d is greater than maxLen %d", fragment.GetMinLen(), fragment.GetMaxLen())
	}
	if fragment.MaxFragments != nil {
		if fragment.GetMaxFragments() < 0 {
			return fmt.Errorf("TCPFragment maxFragments %d is negative", fragment.GetMaxFragments())
		}
		if fragment.GetMaxFragments() == 1 {
			return fmt.Errorf("TCPFragment maxFragments %d must be 0 or at least 2", fragment.GetMaxFragments())
		}
		if fragment.GetMaxFragments() > maxTCPFragments {
			return fmt.Errorf("TCPFragment maxFragments %d exceeds maximum value %d", fragment.GetMaxFragments(), maxTCPFragments)
		}
	}
	return nil
}

func validateNoncePattern(nonce *appctlpb.NoncePattern) error {
	if nonce == nil {
		return nil
	}
	if nonce.MinLen != nil {
		if nonce.GetMinLen() < 0 {
			return fmt.Errorf("NoncePattern minLen %d is negative", nonce.GetMinLen())
		}
		if nonce.GetMinLen() > maxNoncePatternLen {
			return fmt.Errorf("NoncePattern minLen %d exceeds maximum value %d", nonce.GetMinLen(), maxNoncePatternLen)
		}
	}
	if nonce.MaxLen != nil {
		if nonce.GetMaxLen() < 0 {
			return fmt.Errorf("NoncePattern maxLen %d is negative", nonce.GetMaxLen())
		}
		if nonce.GetMaxLen() > maxNoncePatternLen {
			return fmt.Errorf("NoncePattern maxLen %d exceeds maximum value %d", nonce.GetMaxLen(), maxNoncePatternLen)
		}
	}
	if nonce.MinLen != nil && nonce.MaxLen != nil {
		if nonce.GetMinLen() > nonce.GetMaxLen() {
			return fmt.Errorf("NoncePattern minLen %d is greater than maxLen %d", nonce.GetMinLen(), nonce.GetMaxLen())
		}
	}
	for i, hexStr := range nonce.GetCustomHexStrings() {
		decoded, err := hex.DecodeString(hexStr)
		if err != nil {
			return fmt.Errorf("NoncePattern customHexStrings[%d] %q is not a valid hex string: %w", i, hexStr, err)
		}
		if len(decoded) > maxNoncePatternLen {
			return fmt.Errorf("NoncePattern customHexStrings[%d] decoded length %d exceeds maximum %d bytes", i, len(decoded), maxNoncePatternLen)
		}
	}
	return nil
}

func validatePaddingPattern(padding *appctlpb.PaddingPattern) error {
	if padding == nil {
		return nil
	}
	if padding.MaxMiddlePaddingLen != nil {
		if padding.GetMaxMiddlePaddingLen() < 0 {
			return fmt.Errorf("PaddingPattern maxMiddlePaddingLen %d is negative", padding.GetMaxMiddlePaddingLen())
		}
		if padding.GetMaxMiddlePaddingLen() > maxPaddingLen {
			return fmt.Errorf("PaddingPattern maxMiddlePaddingLen %d exceeds maximum value %d", padding.GetMaxMiddlePaddingLen(), maxPaddingLen)
		}
	}
	if padding.MaxEndPaddingLen != nil {
		if padding.GetMaxEndPaddingLen() < 0 {
			return fmt.Errorf("PaddingPattern maxEndPaddingLen %d is negative", padding.GetMaxEndPaddingLen())
		}
		if padding.GetMaxEndPaddingLen() > maxPaddingLen {
			return fmt.Errorf("PaddingPattern maxEndPaddingLen %d exceeds maximum value %d", padding.GetMaxEndPaddingLen(), maxPaddingLen)
		}
	}
	return nil
}

func validateLowEntropyPattern(lowEntropy *appctlpb.LowEntropyPattern) error {
	if lowEntropy == nil {
		return nil
	}
	if lowEntropy.Mode != nil {
		if _, ok := appctlpb.LowEntropyMode_name[int32(lowEntropy.GetMode())]; !ok {
			return fmt.Errorf("LowEntropyPattern mode %d is invalid", lowEntropy.GetMode())
		}
	}
	if lowEntropy.MaskRotation != nil {
		if _, ok := appctlpb.LowEntropyMaskRotation_name[int32(lowEntropy.GetMaskRotation())]; !ok {
			return fmt.Errorf("LowEntropyPattern maskRotation %d is invalid", lowEntropy.GetMaskRotation())
		}
	}
	return nil
}
