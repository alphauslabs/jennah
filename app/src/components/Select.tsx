"use client";

import { useMemo, type CSSProperties } from "react";
import { Select as BaseSelect } from "@base-ui/react/select";

export interface SelectOption {
  value: string;
  label: string;
  disabled?: boolean;
}

export interface SelectOptionGroup {
  label: string;
  options: readonly SelectOption[];
}

export default function Select({
  value,
  onChange,
  options,
  groups,
  id,
  name,
  placeholder,
  disabled = false,
  required = false,
  size = "default",
  className,
  style,
  "aria-label": ariaLabel,
  "aria-labelledby": ariaLabelledBy,
}: {
  value: string;
  onChange: (value: string) => void;
  options?: readonly SelectOption[];
  groups?: readonly SelectOptionGroup[];
  id?: string;
  name?: string;
  placeholder?: string;
  disabled?: boolean;
  required?: boolean;
  size?: "default" | "small";
  className?: string;
  style?: CSSProperties;
  "aria-label"?: string;
  "aria-labelledby"?: string;
}) {
  const flatItems = useMemo(() => {
    const map: Record<string, string> = {};
    if (options) {
      for (const opt of options) {
        map[opt.value] = opt.label;
      }
    }
    if (groups) {
      for (const group of groups) {
        for (const opt of group.options) {
          map[opt.value] = opt.label;
        }
      }
    }
    return map;
  }, [options, groups]);

  const hasCurrentOption = Object.prototype.hasOwnProperty.call(flatItems, value);
  const rootValue: string | null = hasCurrentOption ? value : placeholder ? null : value;

  const triggerClass = [
    "input",
    "select-trigger",
    size === "small" ? "select-trigger--small" : "",
    className ?? "",
  ]
    .filter(Boolean)
    .join(" ");

  return (
    <BaseSelect.Root
      items={flatItems}
      value={rootValue}
      onValueChange={(next) => {
        if (typeof next === "string") {
          onChange(next);
        }
      }}
      id={id}
      name={name}
      disabled={disabled}
      required={required}
      modal={false}
    >
      <BaseSelect.Trigger
        className={triggerClass}
        style={style}
        aria-label={ariaLabel}
        aria-labelledby={ariaLabelledBy}
      >
        <BaseSelect.Value className="select-value" placeholder={placeholder} />
        <BaseSelect.Icon className="select-icon" aria-hidden="true">
          <svg
            viewBox="0 0 16 16"
            fill="none"
            stroke="currentColor"
            strokeWidth="1.6"
            strokeLinecap="round"
            strokeLinejoin="round"
          >
            <polyline points="4 6 8 10 12 6" />
          </svg>
        </BaseSelect.Icon>
      </BaseSelect.Trigger>

      <BaseSelect.Portal>
        <BaseSelect.Positioner
          className="select-positioner"
          sideOffset={4}
          collisionPadding={12}
          alignItemWithTrigger={false}
        >
          <BaseSelect.Popup className="select-popup">
            <BaseSelect.List className="select-list">
              {options?.map((opt) => (
                <SelectOptionItem key={opt.value} option={opt} />
              ))}
              {groups?.map((group, idx) => (
                <BaseSelect.Group key={group.label} className="select-group">
                  {idx > 0 || (options && options.length > 0) ? (
                    <BaseSelect.Separator className="select-separator" />
                  ) : null}
                  <BaseSelect.GroupLabel className="select-group-label">
                    {group.label}
                  </BaseSelect.GroupLabel>
                  {group.options.map((opt) => (
                    <SelectOptionItem key={opt.value} option={opt} />
                  ))}
                </BaseSelect.Group>
              ))}
            </BaseSelect.List>
          </BaseSelect.Popup>
        </BaseSelect.Positioner>
      </BaseSelect.Portal>
    </BaseSelect.Root>
  );
}

function SelectOptionItem({ option }: { option: SelectOption }) {
  return (
    <BaseSelect.Item
      value={option.value}
      disabled={option.disabled}
      className="select-item"
    >
      <BaseSelect.ItemIndicator className="select-item-indicator" aria-hidden="true">
        <svg
          viewBox="0 0 16 16"
          fill="none"
          stroke="currentColor"
          strokeWidth="2"
          strokeLinecap="round"
          strokeLinejoin="round"
        >
          <polyline points="3.5 8.5 6.5 11.5 12.5 4.5" />
        </svg>
      </BaseSelect.ItemIndicator>
      <BaseSelect.ItemText className="select-item-text">
        {option.label}
      </BaseSelect.ItemText>
    </BaseSelect.Item>
  );
}
