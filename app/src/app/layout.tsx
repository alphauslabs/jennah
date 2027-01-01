import type { Metadata } from "next";
import { cookies } from "next/headers";
import { parseThemePreference, THEME_COOKIE_NAME } from "@/lib/theme";
import ToastHost from "@/components/ToastHost";
import { TooltipProvider } from "@/components/Tooltip";
import "./globals.css";

export const metadata: Metadata = {
  title: {
    default: "Jennah Console",
    template: "%s — Jennah Console",
  },
  description: "Jennah: the system of record for agent state",
};

export default async function RootLayout({ children }: { children: React.ReactNode }) {
  const theme = parseThemePreference((await cookies()).get(THEME_COOKIE_NAME)?.value);
  return (
    <html lang="en" data-theme={theme}>
      <body>
        <TooltipProvider>{children}</TooltipProvider>
        <ToastHost />
      </body>
    </html>
  );
}
