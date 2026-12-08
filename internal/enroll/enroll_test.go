package enroll

import "testing"

func TestFieldsLoaded(t *testing.T) {
	if len(Fields) < 190 {
		t.Fatalf("expected ~198 fields, got %d", len(Fields))
	}
}

func TestGenerate_Profiles(t *testing.T) {
	b := Generate("balanced", "telemetry.example.com", 8443)
	if b.Hostname != "telemetry.example.com" || b.Port != 8443 || !b.PreferTyped {
		t.Errorf("ftc header wrong: %+v", b)
	}
	// Drive fields are realtime (1s) in balanced.
	if loc, ok := b.Fields["Location"]; !ok || loc["interval_seconds"] != 1 {
		t.Errorf("Location should be 1s in balanced, got %v", b.Fields["Location"])
	}
	// energy responsive → resend present.
	if soc, ok := b.Fields["Soc"]; !ok || soc["interval_seconds"] != 15 || soc["resend_interval_seconds"] == 0 {
		t.Errorf("Soc should be responsive w/ resend, got %v", b.Fields["Soc"])
	}
	// eco drops diagnostic + media.
	eco := Generate("eco", "x", 443)
	if _, ok := eco.Fields["DiStatorTempF"]; ok {
		t.Errorf("eco should not enroll diagnostic DiStatorTempF")
	}
	if len(eco.Fields) >= len(b.Fields) {
		t.Errorf("eco (%d) should enroll fewer than balanced (%d)", len(eco.Fields), len(b.Fields))
	}
	// live enrolls the most.
	live := Generate("live", "x", 443)
	if len(live.Fields) < len(b.Fields) {
		t.Errorf("live (%d) should enroll >= balanced (%d)", len(live.Fields), len(b.Fields))
	}
}

func TestEstimateCost(t *testing.T) {
	e := EstimateCost(Generate("balanced", "x", 443))
	if e.EnrolledFields == 0 || e.SignalsHigh < e.SignalsLow || e.USDHigh <= 0 {
		t.Errorf("implausible estimate: %+v", e)
	}
}

func TestGenerate_RequiredMinimumDelta(t *testing.T) {
	// Tesla rejects the whole config if one of these fields has no minimum_delta.
	for _, profile := range Profiles {
		ftc := Generate(profile, "x", 443)
		for field, need := range requiredMinimumDelta {
			fc, enrolled := ftc.Fields[field]
			if !enrolled {
				continue // the profile leaves it off; nothing to send
			}
			if fc["minimum_delta"] < need {
				t.Errorf("profile %s: %s minimum_delta = %d, want >= %d", profile, field, fc["minimum_delta"], need)
			}
		}
	}
	// SelfDrivingMilesSinceReset is a diagnostic field: enrolled by balanced (and live).
	if fc, ok := Generate("balanced", "x", 443).Fields["SelfDrivingMilesSinceReset"]; !ok || fc["minimum_delta"] != 1 {
		t.Errorf("balanced: SelfDrivingMilesSinceReset = %v, want enrolled with minimum_delta 1", fc)
	}
	// Fields Tesla does not require it for stay without one.
	if _, ok := Generate("balanced", "x", 443).Fields["Location"]["minimum_delta"]; ok {
		t.Errorf("Location should not get a minimum_delta")
	}
}

// Gear is sent only when it changes, so a shift lost in a network handoff
// stayed wrong until the next one. Every profile that enrolls Gear resends it.
func TestGenerate_GearResends(t *testing.T) {
	for profile, want := range map[string]int{"balanced": gearResend, "live": gearResend, "eco": tiers["responsive"].resend} {
		g, ok := Generate(profile, "x", 443).Fields["Gear"]
		if !ok || g["resend_interval_seconds"] != want {
			t.Errorf("%s Gear = %v, want resend %d", profile, g, want)
		}
	}
	// The other drive fields are unchanged: Location stays send-on-change.
	if loc := Generate("balanced", "x", 443).Fields["Location"]; loc["resend_interval_seconds"] != 0 {
		t.Errorf("balanced Location = %v, want no resend", loc)
	}
}
