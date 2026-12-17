import { describe, expect, it } from "vitest";
import { resolveAgentBase } from "../agent";

describe("resolveAgentBase", () => {
  it("uses an explicit configured URL", () => {
    expect(
      resolveAgentBase(
        { hostname: "doctor.strata.local", protocol: "http:" },
        "https://agent.example.com/"
      )
    ).toBe("https://agent.example.com");
  });

  it("uses the sibling agent host in a domain deployment", () => {
    expect(
      resolveAgentBase({ hostname: "doctor.strata.local", protocol: "http:" })
    ).toBe("http://agent.strata.local");
    expect(
      resolveAgentBase({ hostname: "monofs.example.com", protocol: "https:" })
    ).toBe("https://agent.example.com");
  });

  it("keeps port 9191 for local development", () => {
    expect(
      resolveAgentBase({ hostname: "localhost", protocol: "http:" })
    ).toBe("http://localhost:9191");
    expect(
      resolveAgentBase({ hostname: "127.0.0.1", protocol: "https:" })
    ).toBe("https://127.0.0.1:9191");
  });

  it("does not rewrite IP literals or single-label hosts", () => {
    expect(
      resolveAgentBase({ hostname: "10.0.0.5", protocol: "http:" })
    ).toBe("http://10.0.0.5:9191");
    expect(
      resolveAgentBase({ hostname: "doctor", protocol: "http:" })
    ).toBe("http://doctor:9191");
  });
});
