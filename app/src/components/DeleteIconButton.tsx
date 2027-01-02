"use client";

import Tooltip from "@/components/Tooltip";

// DeleteIconButton is the quiet table-row destructive trigger used across the
// console (members, invitations, roles, domains, approvers, API keys, MCP apps,
// gateway rules). Muted at rest so multi-row tables stay calm; shifts to danger
// styling on hover/focus, explains the exact verb in a Base UI Tooltip, and
// pairs with solid-red buttons inside ConfirmDialog or inline confirmation.
export default function DeleteIconButton({
  label,
  onClick,
  disabled = false,
  busy = false,
}: {
  label: string;
  onClick: () => void;
  disabled?: boolean;
  busy?: boolean;
}) {
  return (
    <Tooltip content={label}>
      <button
        type="button"
        className="btn-icon-danger"
        aria-label={label}
        disabled={disabled || busy}
        onClick={onClick}
      >
        {busy ? (
          <span
            className="spinner"
            role="status"
            aria-label={label}
            style={{ width: 13, height: 13 }}
          />
        ) : (
          <svg
            viewBox="0 0 16 16"
            width="15"
            height="15"
            fill="none"
            stroke="currentColor"
            strokeWidth="1.5"
            strokeLinecap="round"
            strokeLinejoin="round"
            aria-hidden="true"
          >
            <path d="M2.5 4.25h11" />
            <path d="M6 2.5h4" />
            <path d="M4.25 4.25l.6 8.5a1 1 0 0 0 1 .95h4.3a1 1 0 0 0 1-.95l.6-8.5" />
            <path d="M6.75 7v4.25" />
            <path d="M9.25 7v4.25" />
          </svg>
        )}
      </button>
    </Tooltip>
  );
}
