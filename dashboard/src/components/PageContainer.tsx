import type { ReactNode } from "react";
import { Box } from "@chakra-ui/react";

/** The one page column: every page and host tab shares its width and gutters. */
export function PageContainer({ children, fill }: { children: ReactNode; fill?: boolean }) {
  return (
    <Box
      data-testid="page-container"
      data-fill={fill || undefined}
      w="full"
      maxW="5xl"
      mx="auto"
      px={{ base: "4", md: "8" }}
      pb="8"
      {...(fill ? { h: "full", minH: "0", display: "flex", flexDirection: "column" } : {})}
    >
      {children}
    </Box>
  );
}
