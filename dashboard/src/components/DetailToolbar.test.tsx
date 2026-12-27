import { screen } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import { renderWithChakra } from "../test/helpers";
import { fillOf } from "../test/fill";
import { DangerZone } from "./DetailToolbar";

describe("DangerZone", () => {
  it("is a filled panel, so the page dot grid never shows through", () => {
    renderWithChakra(<DangerZone title="Delete this bucket" description="Gone for good" label="Delete" onDelete={vi.fn()} />);
    const panel = screen.getByRole("button", { name: "Delete" }).parentElement!;
    expect(fillOf(panel)).toBe("bg");
  });
});
