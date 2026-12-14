// Single overlay entry point for console extensions.
// Public alphauslabs/jennah exports ossExtensions from "./oss".
// Private jennah-enterprise/app-overlay overwrites this file to export
// enterpriseExtensions from "./enterprise".
export { ossExtensions as consoleExtensions } from "./oss";
export type {
  BannerSlotProps,
  ConsoleExtensions,
  ExtensionNavIcon,
  ExtensionNavItem,
  ExtensionNavPlacement,
  LoginProviderSlot,
} from "./types";
