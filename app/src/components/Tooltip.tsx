"use client";

import { createContext, useContext, type ReactElement, type ReactNode } from "react";
import { Tooltip as BaseTooltip } from "@base-ui/react/tooltip";

const SidebarCollapsedContext = createContext(false);

export function SidebarCollapsedProvider({
  collapsed,
  children,
}: {
  collapsed: boolean;
  children: ReactNode;
}) {
  return (
    <SidebarCollapsedContext.Provider value={collapsed}>
      {children}
    </SidebarCollapsedContext.Provider>
  );
}

export function SidebarTooltip({
  label,
  children,
}: {
  label: string;
  children: ReactElement;
}) {
  const collapsed = useContext(SidebarCollapsedContext);
  return (
    <Tooltip content={label} side="right" disabled={!collapsed}>
      {children}
    </Tooltip>
  );
}

export function TooltipProvider({ children }: { children: ReactNode }) {
  return (
    <BaseTooltip.Provider delay={250} timeout={400}>
      {children}
    </BaseTooltip.Provider>
  );
}

export default function Tooltip({
  content,
  side = "top",
  sideOffset = 6,
  disabled = false,
  children,
}: {
  content: ReactNode;
  side?: "top" | "bottom" | "left" | "right";
  sideOffset?: number;
  disabled?: boolean;
  children: ReactElement;
}) {
  const isDisabled = disabled || !content;

  return (
    <BaseTooltip.Root disabled={isDisabled}>
      <BaseTooltip.Trigger render={children} disabled={isDisabled} />
      <BaseTooltip.Portal>
        <BaseTooltip.Positioner
          side={side}
          sideOffset={sideOffset}
          className="tooltip-positioner"
        >
          <BaseTooltip.Popup className="tooltip-popup">
            {content}
            <BaseTooltip.Arrow className="tooltip-arrow" />
          </BaseTooltip.Popup>
        </BaseTooltip.Positioner>
      </BaseTooltip.Portal>
    </BaseTooltip.Root>
  );
}
