export const PROFILES: {
  name: string;
  deviceType: number;
  model: string;
  columns: number;
  rows: number;
  id: string;
  page: string;
  keys: Record<string, string>;
  dials?: Record<string, string>;
  infobar?: boolean;
}[];
export function pageFolder(uuid: string): string;
export function profileFiles(): Map<string, Buffer>;
