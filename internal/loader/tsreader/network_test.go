package tsreader

import (
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

func TestLoadNetworkStackTypeScript(t *testing.T) {
	dir := environmentOrderService(t, map[string]string{
		"src/stack.schema.ts": `import { ShopApi } from "@schemas/shop-api";
import { ShopOrders } from "@schemas/shop-orders";
import { environment, network, stack } from "@superschematic/stack";

declare module "@superschematic/stack" {
  interface Networks {
    tailscale: { values: { tailnetId?: string } };
  }
}

@stack({ deploy: [ShopApi, ShopOrders], expose: [ShopApi] })
export abstract class Shop {}

@network({
  members: [
    ShopApi,
    { of: ShopOrders, worker: "FulfilOrders" },
  ],
  peers: {
    macMini: {
      description: "Office Mac Mini",
      os: "macos",
      ports: {
        imessage: { port: 8090, protocol: "http" },
      },
      calls: [ShopApi],
    },
  },
})
export abstract class DeviceMesh {}

@environment({
  target: "local",
  networks: [
    { of: DeviceMesh, provider: "local", local: { peers: { macMini: "127.0.0.1" } } },
  ],
  settings: [
    {
      of: ShopApi,
      env: {
        PREVIEW_ID: { peer: { network: DeviceMesh, peer: "macMini", port: "imessage" } },
      },
    },
  ],
})
export abstract class Dev {}
`,
	})
	schema, _, err := LoadService(dir)
	if err != nil {
		t.Fatalf("LoadService: %v", err)
	}
	st := ir.StackOf(schema)
	if st == nil {
		t.Fatal("StackOf = nil")
	}
	if len(st.Networks) != 1 || st.Networks[0].Name != "DeviceMesh" {
		t.Fatalf("Networks = %+v", st.Networks)
	}
	net := st.Networks[0]
	if len(net.Members) != 2 || net.Members[0].Service == nil || net.Members[0].Service.Name != "shop-api" || net.Members[1].Worker != "FulfilOrders" {
		t.Fatalf("Members = %+v", net.Members)
	}
	peer := net.Peers["macMini"]
	if peer == nil || peer.OS != "macos" || peer.Ports["imessage"] == nil || peer.Ports["imessage"].Port != 8090 {
		t.Fatalf("peer = %+v", peer)
	}
	if len(peer.Calls) != 1 || peer.Calls[0].Service == nil || peer.Calls[0].Service.Name != "shop-api" {
		t.Fatalf("peer.Calls = %+v", peer.Calls)
	}
	dev := st.Environment("Dev")
	if dev == nil || len(dev.Networks) != 1 || dev.Networks[0].Of != "DeviceMesh" || dev.Networks[0].Provider != "local" {
		t.Fatalf("Dev.Networks = %+v", dev.Networks)
	}
	ev := dev.Settings[0].Env["PREVIEW_ID"]
	if ev.Peer == nil || ev.Peer.Network != "DeviceMesh" || ev.Peer.Peer != "macMini" || ev.Peer.Port != "imessage" {
		t.Fatalf("PREVIEW_ID = %+v", ev)
	}
}
