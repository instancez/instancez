import type { ReactNode } from "react";
import { Plus, X, type LucideIcon } from "lucide-react";
import { HStack, IconButton, Text, VStack } from "@chakra-ui/react";
import { Input, Section } from "./ui";

interface OriginListProps {
  title: string;
  icon: LucideIcon;
  description: ReactNode;
  values: string[];
  onChange: (values: string[]) => void;
  isValid: (value: string) => boolean;
  error: string;
  itemLabel: string;
  addLabel: string;
}

export function OriginList({ title, icon, description, values, onChange, isValid, error, itemLabel, addLabel }: OriginListProps) {
  return (
    <Section title={title} icon={icon}>
      <VStack gap="3" align="stretch">
        <Text fontSize="xs" color="fg.muted">{description}</Text>
        {values.map((value, i) => (
          <VStack key={i} gap="1" align="stretch">
            <HStack gap="2">
              <Input
                aria-label={`${itemLabel} ${i + 1}`}
                mono
                value={value}
                onChange={(e) => { onChange(values.map((v, j) => (j === i ? e.target.value : v))); }}
                placeholder="https://app.example.com"
              />
              <IconButton
                aria-label={`Remove ${itemLabel} ${i + 1}`}
                size="sm"
                variant="ghost"
                onClick={() => { onChange(values.filter((_, j) => j !== i)); }}
              >
                <X size={16} />
              </IconButton>
            </HStack>
            {value.trim() !== "" && !isValid(value.trim()) && (
              <Text fontSize="xs" color="fg.error">{error}</Text>
            )}
          </VStack>
        ))}
        <HStack
          as="button"
          gap="2"
          fontSize="sm"
          color="fg.muted"
          onClick={() => { onChange([...values, ""]); }}
          _hover={{ color: "fg" }}
          alignSelf="start"
        >
          <Plus size={16} />
          <Text>{addLabel}</Text>
        </HStack>
      </VStack>
    </Section>
  );
}
