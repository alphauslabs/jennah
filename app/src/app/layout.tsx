import type { Metadata } from "next";
import "./globals.css";

export const metadata: Metadata = {
  title: "Jennah Console",
  description: "Jennah: the system of record for agent state",
};

export default function RootLayout({ children }: { children: React.ReactNode }) {
  return (
    <html lang="en">
      <body>{children}</body>
    </html>
  );
}
