import type { SetupStepSpec } from "../pages/libraries/api";

export const bookSetupSteps: SetupStepSpec[] = [
  {
    key: "folders",
    title: "Choose your book folders",
    body: "Add the folders that hold your e-books and audiobooks.",
    grant: "folders",
    required: true,
  },
  {
    key: "scan",
    title: "Find your books",
    body: "Scan your folders to add books to the library.",
    action: "/ether/action/scan",
    actionLabel: "Scan folders",
    required: true,
  },
  {
    key: "app",
    title: "Connect a reading app",
    body: "Use the address and access token to sign in to your reading app.",
    appToken: "opds",
    optional: true,
  },
  {
    key: "first-book",
    title: "Open a book in your app",
    body: "Open any book to check that your app can reach Ether.",
    test: "/ether/v1/setup/first-book/test",
    waitFor: true,
    optional: true,
  },
  {
    key: "sources",
    title: "Review your sources",
    body: "Check that the sources you want to use are turned on.",
    link: "/sources",
    linkLabel: "Open Sources",
    test: "/ether/v1/setup/sources/test",
    optional: true,
  },
];
