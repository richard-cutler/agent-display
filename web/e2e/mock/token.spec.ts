import { expect, test, tile } from "./fixtures.ts";

const token = "c2VjcmV0LXRva2VuLWZvci10aGUtbW9jay1kYXNoYm9hcmQ";

test.describe("in token mode", () => {
  test.use({ mockOptions: { token } });

  test("a link with the token exchanges it for the cookie and drops it from the address bar", async ({ page, mock }) => {
    await page.goto(`${mock.url}/#/s/scratch?token=${token}`);
    await expect(page).toHaveURL(/\/#\/s\/scratch$/);
    await expect(page.getByTestId("viewer")).toHaveAttribute("data-state", "connected");
    expect(mock.tokenPosts).toEqual([token]);
    const cookies = await page.context().cookies();
    // Named per port, so dashboards on other ports keep their own.
    expect(cookies.find((c) => c.name === `agent_display_token_${mock.port}`)?.httpOnly).toBe(true);
    // The history entry holds no token either.
    expect(await page.evaluate(() => location.href.includes("token"))).toBe(false);
    await page.keyboard.press("g");
    await expect(tile(page, "scratch")).toHaveAttribute("data-live", "");
    // A reload works from the cookie alone.
    await page.reload();
    await expect(page.getByTestId("tile")).toHaveCount(3);
  });

  test("the grid link form #/?token= works too", async ({ page, mock }) => {
    await page.goto(`${mock.url}/#/?token=${token}`);
    await expect(page).toHaveURL(/\/#\/$/);
    await expect(page.getByTestId("tile")).toHaveCount(3);
  });

  test("without the token the page says how to get one", async ({ page, mock, problems }) => {
    problems.expect(/401 \(Unauthorized\)/);
    await page.goto(mock.url);
    await expect(page.getByTestId("notice")).toContainText("This dashboard needs a token");
    // Then the link from agent-display open, in the same tab.
    await page.goto(`${mock.url}/#/s/scratch?token=${token}`);
    await expect(page.getByTestId("viewer")).toHaveAttribute("data-state", "connected");
    await expect(page.getByTestId("notice")).toHaveCount(0);
  });

  test("a tab refused for the token comes back once another tab has the cookie", async ({ page, mock, problems }) => {
    problems.expect(/401 \(Unauthorized\)/);
    await page.goto(mock.url);
    await expect(page.getByTestId("notice")).toContainText("This dashboard needs a token");
    await expect(page.getByTestId("notice")).toContainText("after a dashboard restart it needs a new link");
    const other = await page.context().newPage();
    await other.goto(`${mock.url}/#/?token=${token}`);
    await expect(other.getByTestId("tile")).toHaveCount(3);
    await expect(page.getByTestId("notice")).toHaveCount(0, { timeout: 10_000 });
    await expect(page.getByTestId("tile")).toHaveCount(3);
    await expect(page.getByTestId("stream")).toHaveAttribute("data-state", "open");
    await other.close();
  });

  test("a deep link without the token shows the notice", async ({ page, mock, problems }) => {
    problems.expect(/401 \(Unauthorized\)/);
    await page.goto(`${mock.url}/#/s/scratch`);
    await expect(page.getByTestId("notice")).toContainText("This dashboard needs a token");
    await expect(page.getByTestId("notice")).toContainText("agent-display open");
    // The stream was refused too, and is tried again only every 5 s.
    await expect(page.getByTestId("viewer")).toHaveAttribute("data-state", "forbidden");
    await expect.poll(() => mock.sockets).toBe(0);
    await page.waitForTimeout(1200);
    expect(mock.streams).toHaveLength(1);
  });

  test("a wrong token is refused", async ({ page, mock, problems }) => {
    problems.expect(/401 \(Unauthorized\)/);
    await page.goto(`${mock.url}/#/s/scratch?token=wrong`);
    await expect(page).toHaveURL(/#\/s\/scratch$/);
    await expect(page.getByTestId("notice")).toContainText("The token in the link was refused");
  });

  test("a stream refused with 4003 says so and tries again every 5 s", async ({ page, mock }) => {
    await page.goto(`${mock.url}/#/s/scratch?token=${token}`);
    await expect(page.getByTestId("viewer")).toHaveAttribute("data-state", "connected");
    mock.token = "rotated";
    mock.drop("scratch", 4003);
    await expect(page.getByTestId("viewer")).toHaveAttribute("data-state", "forbidden");
    await expect(page.getByTestId("overlay")).toContainText("refused this page's token");
    const n = mock.streams.length;
    await expect.poll(() => mock.streams.length, { timeout: 8000 }).toBeGreaterThan(n);
    // Still refused: the overlay stays as it was, without a flash of "Connecting".
    await expect(page.getByTestId("viewer")).toHaveAttribute("data-state", "forbidden");
    // The cookie comes back (here by posting the new token, as a fresh
    // link does): the next try connects.
    mock.token = token;
    await expect(page.getByTestId("viewer")).toHaveAttribute("data-state", "connected", { timeout: 8000 });
  });

  // A viewer open across a dashboard restart comes back once a fresh
  // link in another tab sets the cookie, as soon as its event stream does.
  test("a viewer refused after a restart reconnects with the event stream", async ({ page, mock, problems }) => {
    problems.expect(/401 \(Unauthorized\)/);
    await page.goto(`${mock.url}/#/s/scratch?token=${token}`);
    await expect(page.getByTestId("viewer")).toHaveAttribute("data-state", "connected");
    // The restart: a new token, every socket dropped.
    const fresh = "bmV3LXRva2VuLWFmdGVyLWEtcmVzdGFydC1vZi10aGUtbW9jaw";
    mock.token = fresh;
    mock.dropEvents();
    mock.drop("scratch", 1001);
    await expect(page.getByTestId("viewer")).toHaveAttribute("data-state", "forbidden", { timeout: 10_000 });
    await expect(page.getByTestId("stream")).toHaveAttribute("data-state", "unauthorized");
    const other = await page.context().newPage();
    await other.goto(`${mock.url}/#/?token=${fresh}`);
    await expect(other.getByTestId("tile")).toHaveCount(3);
    await expect(page.getByTestId("stream")).toHaveAttribute("data-state", "open", { timeout: 10_000 });
    // At once with the event stream, not at the next 5 s try.
    await expect(page.getByTestId("viewer")).toHaveAttribute("data-state", "connected", { timeout: 1500 });
    await other.close();
  });
});
