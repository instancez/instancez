import type { ReactNode } from "react";
import { Box, Tabs } from "@chakra-ui/react";
import { Panel } from "./ui";

interface DetailTabsProps {
  tabs: { value: string; label: string }[];
  value?: string;
  defaultValue?: string;
  onValueChange?: (value: string) => void;
  children: ReactNode;
}

export function DetailTabs({ tabs, value, defaultValue, onValueChange, children }: DetailTabsProps) {
  return (
    <Panel data-testid="detail-tabs">
      <Tabs.Root
        value={value}
        defaultValue={defaultValue}
        onValueChange={(e) => onValueChange?.(e.value)}
        lazyMount
        unmountOnExit
      >
        <Tabs.List borderBottomWidth="1px" gap="1" px="3">
          {tabs.map((tab) => (
            <Tabs.Trigger
              key={tab.value}
              value={tab.value}
              fontSize="sm"
              fontWeight="medium"
              color="fg.muted"
              px="4"
              py="3"
              h="auto"
              mb="-1px"
              cursor="pointer"
              _selected={{ color: "accent", borderBottomWidth: "2px", borderColor: "accent" }}
              _hover={{ color: "fg" }}
            >
              {tab.label}
            </Tabs.Trigger>
          ))}
        </Tabs.List>
        <Box px="4" pb="4">{children}</Box>
      </Tabs.Root>
    </Panel>
  );
}
