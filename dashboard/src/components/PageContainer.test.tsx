import { describe, it, expect } from "vitest";
import { screen } from "@testing-library/react";
import { renderWithChakra } from "../test/helpers";
import { PageContainer } from "./PageContainer";

describe("PageContainer", () => {
  it("wraps its children in the shared page column", () => {
    renderWithChakra(<PageContainer><p>body</p></PageContainer>);
    expect(screen.getByTestId("page-container")).toContainElement(screen.getByText("body"));
  });

  it("can fill its parent's height for viewers like logs", () => {
    renderWithChakra(<PageContainer fill><p>body</p></PageContainer>);
    expect(screen.getByTestId("page-container")).toHaveAttribute("data-fill", "true");
  });
});
