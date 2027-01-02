"use client";

import { Checkbox as BaseCheckbox } from "@base-ui/react/checkbox";

// Shared checkbox built on Base UI Checkbox so every form option and permission
// list shares consistent focus rings, keyboard handling, disabled states, and
// light/dark theming while keeping native form serialization (`name`/`value`).
export default function Checkbox({
  id,
  name,
  value,
  checked,
  defaultChecked,
  disabled,
  onCheckedChange,
  "aria-label": ariaLabel,
  className,
}: {
  id?: string;
  name?: string;
  value?: string;
  checked?: boolean;
  defaultChecked?: boolean;
  disabled?: boolean;
  onCheckedChange?: (checked: boolean) => void;
  "aria-label"?: string;
  className?: string;
}) {
  return (
    <BaseCheckbox.Root
      id={id}
      name={name}
      value={value}
      checked={checked}
      defaultChecked={defaultChecked}
      disabled={disabled}
      onCheckedChange={onCheckedChange ? (next) => onCheckedChange(next) : undefined}
      aria-label={ariaLabel}
      className={className ? `ui-checkbox ${className}` : "ui-checkbox"}
    >
      <BaseCheckbox.Indicator className="ui-checkbox-indicator" keepMounted>
        <svg
          viewBox="0 0 12 12"
          width="10"
          height="10"
          fill="none"
          stroke="currentColor"
          strokeWidth="2"
          strokeLinecap="round"
          strokeLinejoin="round"
          aria-hidden="true"
        >
          <path d="M2.25 6.25L4.75 8.75L9.75 3.5" />
        </svg>
      </BaseCheckbox.Indicator>
    </BaseCheckbox.Root>
  );
}
