import { describe, it, expect, vi } from "vitest";
import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import { Tabs } from "@chakra-ui/react";
import { renderWithChakra } from "../test/helpers";
import { DetailTabs } from "./DetailTabs";

const tabs = [
  { value: "one", label: "One" },
  { value: "two", label: "Two" },
];

describe("DetailTabs", () => {
  it("keeps the tab bar and the open content inside one card", () => {
    renderWithChakra(
      <DetailTabs tabs={tabs} defaultValue="one">
        <Tabs.Content value="one">first body</Tabs.Content>
      </DetailTabs>,
    );
    const card = within(screen.getByTestId("detail-tabs"));
    expect(card.getByRole("tablist")).toBeTruthy();
    expect(card.getByText("first body")).toBeTruthy();
  });

  it("reports the picked tab", async () => {
    const onChange = vi.fn();
    renderWithChakra(<DetailTabs tabs={tabs} value="one" onValueChange={onChange}>{null}</DetailTabs>);
    fireEvent.click(screen.getByRole("tab", { name: "Two" }));
    await waitFor(() => expect(onChange).toHaveBeenCalledWith("two"));
  });

  it("only mounts the open tab", async () => {
    renderWithChakra(
      <DetailTabs tabs={tabs} defaultValue="one">
        <Tabs.Content value="one">first body</Tabs.Content>
        <Tabs.Content value="two">second body</Tabs.Content>
      </DetailTabs>,
    );
    expect(screen.queryByText("second body")).toBeNull();
    fireEvent.click(screen.getByRole("tab", { name: "Two" }));
    expect(await screen.findByText("second body")).toBeTruthy();
    await waitFor(() => expect(screen.queryByText("first body")).toBeNull());
  });
});
