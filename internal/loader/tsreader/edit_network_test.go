package tsreader

import "testing"

func TestSetEnvironmentValueNetwork(t *testing.T) {
	tailnet := func(class, val string) EnvironmentValue {
		return EnvironmentValue{
			Class:    class,
			Target:   "gcp",
			Network:  "DeviceMesh",
			Provider: "tailscale",
			Key:      "tailnetId",
			Value:    val,
			Beside:   "provider",
		}
	}

	cases := []struct {
		name      string
		src, want string
		previous  string
		found     bool
	}{
		{
			name: "insert provider object on one-line entry",
			src: `@environment({
  target: "gcp",
  gcp: { project: "acme-prod", region: "us-east1" },
  networks: [{ of: DeviceMesh, provider: "tailscale" }],
})
export abstract class Production {}
`,
			want: `@environment({
  target: "gcp",
  gcp: { project: "acme-prod", region: "us-east1" },
  networks: [{ of: DeviceMesh, provider: "tailscale", tailscale: { tailnetId: "T123456CNTRL" } }],
})
export abstract class Production {}
`,
		},
		{
			name: "insert into empty provider object",
			src: `@environment({
  target: "gcp",
  networks: [{ of: DeviceMesh, provider: "tailscale", tailscale: {} }],
})
export abstract class Production {}
`,
			want: `@environment({
  target: "gcp",
  networks: [{ of: DeviceMesh, provider: "tailscale", tailscale: { tailnetId: "T123456CNTRL" } }],
})
export abstract class Production {}
`,
		},
		{
			name: "insert into existing provider object",
			src: `@environment({
  target: "gcp",
  networks: [{ of: DeviceMesh, provider: "tailscale", tailscale: { displayName: "acme" } }],
})
export abstract class Production {}
`,
			want: `@environment({
  target: "gcp",
  networks: [{ of: DeviceMesh, provider: "tailscale", tailscale: { displayName: "acme", tailnetId: "T123456CNTRL" } }],
})
export abstract class Production {}
`,
		},
		{
			name: "replace existing tailnetId",
			src: `@environment({
  target: "gcp",
  networks: [{ of: DeviceMesh, provider: "tailscale", tailscale: { tailnetId: "TOLD" } }],
})
export abstract class Production {}
`,
			want: `@environment({
  target: "gcp",
  networks: [{ of: DeviceMesh, provider: "tailscale", tailscale: { tailnetId: "T123456CNTRL" } }],
})
export abstract class Production {}
`,
			previous: "TOLD",
			found:    true,
		},
		{
			name: "matching value leaves file unchanged",
			src: `@environment({
  target: "gcp",
  networks: [{ of: DeviceMesh, provider: "tailscale", tailscale: { tailnetId: "T123456CNTRL" } }],
})
export abstract class Production {}
`,
			want: `@environment({
  target: "gcp",
  networks: [{ of: DeviceMesh, provider: "tailscale", tailscale: { tailnetId: "T123456CNTRL" } }],
})
export abstract class Production {}
`,
			previous: "T123456CNTRL",
			found:    true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, prev, found, err := SetEnvironmentValue("stack.schema.ts", []byte(tc.src), tailnet("Production", "T123456CNTRL"))
			if err != nil {
				t.Fatalf("SetEnvironmentValue: %v", err)
			}
			if string(got) != tc.want {
				t.Fatalf("got:\n%s\nwant:\n%s", got, tc.want)
			}
			if prev != tc.previous || found != tc.found {
				t.Fatalf("prev=%q found=%v; want prev=%q found=%v", prev, found, tc.previous, tc.found)
			}
		})
	}
}
