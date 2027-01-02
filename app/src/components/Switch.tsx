"use client";

import { Switch as BaseSwitch } from "@base-ui/react/switch";

// Shared toggle switch built on Base UI Switch for immediate or binary
// enabled/disabled controls across the console.
export default function Switch({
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
    <BaseSwitch.Root
      id={id}
      name={name}
      value={value}
      checked={checked}
      defaultChecked={defaultChecked}
      disabled={disabled}
      onCheckedChange={onCheckedChange ? (next) => onCheckedChange(next) : undefined}
      aria-label={ariaLabel}
      className={className ? `ui-switch ${className}` : "ui-switch"}
    >
      <BaseSwitch.Thumb className="ui-switch-thumb" />
    </BaseSwitch.Root>
  );
}
